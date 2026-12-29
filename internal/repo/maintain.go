package repo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"path"
	"slices"
	"sort"
	"sync"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// ---- prune ----

const (
	minGrace     = 24 * time.Hour
	defaultGrace = 7 * 24 * time.Hour
)

// used collects every blob that some snapshot needs, and counts file contents
// that are lost. An unreadable directory listing is fatal unless tolerant is
// set, since what it refers to would look unused.
func (r *Repo) used(ctx context.Context, idx *index, snaps []Snapshot, tolerant bool, prog func()) (map[crypto.ID]struct{}, int, error) {
	used := map[crypto.ID]struct{}{}
	lost := 0
	var visit func(id crypto.ID) error
	visit = func(id crypto.ID) error {
		if _, ok := used[id]; ok {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := r.loadTree(ctx, idx, id)
		if err != nil && tolerant && ctx.Err() == nil {
			used[id] = struct{}{}
			return nil
		} else if err != nil {
			return err
		}
		used[id] = struct{}{}
		for _, p := range t.Parts {
			used[p] = struct{}{}
		}
		for _, n := range t.Nodes {
			for _, c := range n.Content {
				if _, ok := used[c]; !ok {
					used[c] = struct{}{}
					if len(idx.find(c)) == 0 {
						lost++
					}
				}
			}
			if n.Type == TypeDir {
				if err := visit(n.Subtree); err != nil {
					return err
				}
			}
		}
		if prog != nil {
			prog()
		}
		return nil
	}
	for _, s := range snaps {
		if err := visit(s.Tree); err != nil {
			return nil, 0, fmt.Errorf("snapshot %s: %w", s.ID[:min(8, len(s.ID))], err)
		}
	}
	return used, lost, nil
}

// promised returns the packs in the trash that snapshots removed after since
// need. The packs may have been there for longer than those snapshots are gone:
// unused, then used again, then not.
func (r *Repo) promised(ctx context.Context, idx *index, have map[crypto.ID]int64, since time.Time) (map[*packInfo]bool, error) {
	recs, err := r.removals(ctx)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot
	for _, rec := range recs {
		for _, s := range rec.Snapshots {
			if rec.Time.After(since) && s.Tree != (crypto.ID{}) {
				snaps = append(snaps, s)
			}
		}
	}
	used, _, err := r.used(ctx, idx, snaps, false, nil) // together, as they share most of it
	if err != nil {
		for _, s := range snaps {
			more, _, err := r.used(ctx, idx, []Snapshot{s}, false, nil)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil { // or else it was damaged, and nothing can bring it back
				if used == nil {
					used = more
				}
				for id := range more {
					used[id] = more[id]
				}
			}
		}
	}
	out := map[*packInfo]bool{}
	for id := range used {
		refs := idx.find(id)
		if slices.ContainsFunc(refs, func(ref blobRef) bool {
			size, ok := have[ref.pack.id]
			return ref.pack.trashed == 0 && ok && size == int64(ref.pack.size)
		}) {
			continue
		}
		for _, ref := range refs {
			out[ref.pack] = true
		}
	}
	return out, nil
}

// Prune frees space that no snapshot needs any more. See the package comment
// for why this takes two runs.
func (r *Repo) Prune(ctx context.Context, o PruneOptions) (*PruneResult, error) {
	if o.Grace == 0 {
		o.Grace = defaultGrace
	}
	if o.Grace < minGrace {
		return nil, errors.New("the grace period must be at least 24 hours")
	}
	if o.MaxRepackBytes == 0 {
		o.MaxRepackBytes = 10 << 30
	}
	var held *heldLock
	if !o.DryRun {
		var err error
		if ctx, held, err = r.lock(ctx, lockExclusive); err != nil {
			return nil, err
		}
		defer held.release()
	}
	now, err := r.deletionTime()
	if err != nil {
		return nil, err
	}
	prog := Progress{Phase: "looking for unused data"}
	tick := func() {
		if o.Progress != nil {
			o.Progress(prog)
		}
	}
	tick()
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	snaps, unreadable, err := r.readSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	for id, why := range unreadable {
		return nil, fmt.Errorf("nothing was deleted, because it is unknown what snapshot %s needs (%w); run a check, or remove that snapshot", id, why)
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return nil, err
	}
	// Stored packs that no index object lists may be needed all the same, if the
	// object that listed them was lost.
	garbage, err := r.addLoose(ctx, idx, have)
	if err != nil {
		return nil, err
	}
	packs := idx.all()
	if len(snaps) == 0 && len(packs) > 0 {
		return nil, errors.New("the backup contains data but no snapshots; refusing to delete anything")
	}
	used, lost, err := r.used(ctx, idx, snaps, false, func() { prog.FilesDone++; tick() })
	if err != nil {
		return nil, fmt.Errorf("nothing was deleted, because the backup is damaged: %w", err)
	}
	if lost > 0 {
		r.warn("%d pieces of file content are missing from the backup; run a check to see which files are affected", lost)
	}

	// Decide for every needed blob which copy counts. Everything else is waste.
	usedBytes := map[*packInfo]int64{}
	missed := map[*packInfo]bool{} // gone at the provider, though we still need it
	for id := range used {
		refs, ok := idx.find(id), false
		for _, ref := range refs {
			var size int64
			if size, ok = have[ref.pack.id]; ok && size == int64(ref.pack.size) {
				usedBytes[ref.pack] += int64(ref.blob().length)
				break
			}
			ok = false
		}
		if !ok && len(refs) > 0 {
			missed[refs[0].pack] = true
		}
	}
	if len(missed) > 0 {
		r.warn("%d objects that snapshots need are missing at the provider; run a check to see which files are affected", len(missed))
	}
	// A quarantined pack that we need may be fine after all.
	var doubtful []*packInfo
	for p := range usedBytes {
		if p.trashed < 0 {
			doubtful = append(doubtful, p)
		}
	}
	sound := map[*packInfo]bool{}
	if !o.DryRun {
		if sound, err = r.recheck(ctx, doubtful); err != nil {
			return nil, err
		}
	}
	promised, err := r.promised(ctx, idx, have, now.Add(-o.Grace))
	if err != nil {
		return nil, err
	}
	age := func(t int64) time.Duration { return now.Sub(time.Unix(t, 0)) }
	res := &PruneResult{}
	var keep, dump, repack, recover, expire []*packInfo
	var listed []*packInfo // in the trash, but its index entry has to stay, see packInfo.bare
	sort.Slice(packs, func(i, j int) bool { return packs[i].id.String() < packs[j].id.String() })
	for _, p := range packs {
		n := usedBytes[p]
		size := int64(p.size)
		switch {
		case n > 0 && (p.trashed > 0 || p.loose || sound[p]):
			recover = append(recover, p)
		case p.trashed != 0:
			since := max(p.trashed, -p.trashed)
			if n == 0 && !missed[p] && !promised[p] && age(since) >= o.Grace && age(p.created) >= o.MinRetention &&
				(lost == 0 || len(p.blobs) > 0) {
				expire = append(expire, p)
			} else {
				if p.bare {
					listed = append(listed, p)
				}
				res.PendingPacks++
				res.PendingBytes += size
			}
		case missed[p]:
			keep = append(keep, p) // it might come back, and the next backup deals with it
		case n == 0:
			dump = append(dump, p)
		case r.worthRepacking(p, n, o, now) && res.RepackedBytes+n <= o.MaxRepackBytes:
			repack = append(repack, p)
			res.RepackedBytes += n
		default:
			keep = append(keep, p)
		}
	}
	if lost == 0 { // or else what is missing could be in there
		for id, size := range garbage {
			dump = append(dump, &packInfo{id: id, kind: crypto.Data, size: uint32(min(size, math.MaxUint32)), created: now.Unix()})
		}
	}
	for _, p := range append(slices.Clone(keep), recover...) {
		res.LivePacks++
		res.LiveBytes += int64(p.size)
	}
	for _, p := range append(slices.Clone(dump), repack...) {
		res.TrashedPacks++
		res.TrashedBytes += int64(p.size)
	}
	res.PendingPacks += res.TrashedPacks
	res.PendingBytes += res.TrashedBytes
	res.RepackedPacks, res.RecoveredPacks, res.DeletedPacks = len(repack), len(recover), len(expire)
	for _, p := range expire {
		res.DeletedBytes += int64(p.size)
	}
	if o.DryRun {
		return res, nil
	}
	if err := r.dropRemovals(ctx, now); err != nil {
		return nil, err
	}
	if err := r.dropPins(ctx); err != nil {
		return nil, err
	}
	if len(dump)+len(repack)+len(recover)+len(expire)+len(idx.damaged) == 0 {
		return res, nil
	}

	// 1. Copy the live part of wasteful packs into new ones.
	if len(repack) > 0 {
		prog = Progress{Phase: "repacking", BytesTotal: res.RepackedBytes}
		s := r.newSaver(ctx, idx, 0, false, true)
		var failed []*packInfo
		for _, p := range repack {
			if err := r.copyLive(s, idx, p, used); err != nil {
				if s.ctx.Err() != nil {
					break
				}
				r.warn("pack %s stays as it is, because it cannot be read completely: %v", p.id.Short(), err)
				failed = append(failed, p)
			}
			prog.BytesDone += usedBytes[p]
			tick()
		}
		if err := s.finish(); err != nil {
			return nil, err
		}
		for _, p := range failed {
			repack = slices.DeleteFunc(repack, func(q *packInfo) bool { return q == p })
			keep = append(keep, p)
			res.RepackedPacks--
			res.RepackedBytes -= usedBytes[p]
			res.TrashedPacks--
			res.TrashedBytes -= int64(p.size)
			res.PendingPacks--
			res.PendingBytes -= int64(p.size)
			res.LivePacks++
			res.LiveBytes += int64(p.size)
		}
	}
	prog = Progress{Phase: "updating the index"}
	tick()

	// 2. Rewrite the index objects that mention packs which are no longer live.
	r.idxMu.Lock()
	idxFiles, trFiles := map[string][]crypto.ID{}, map[string][]*packInfo{}
	for k, v := range r.idxFiles {
		idxFiles[k] = v
	}
	for k, v := range r.trFiles {
		trFiles[k] = v
	}
	r.idxMu.Unlock()
	live := map[crypto.ID]*packInfo{}
	for _, p := range append(slices.Clone(keep), listed...) {
		live[p.id] = p
	}
	small := 0
	for _, ids := range idxFiles {
		if len(ids) < smallIndex {
			small++
		}
	}
	var oldIndex []string
	moved := slices.Clone(recover)
	inOld := map[crypto.ID]bool{}
	for _, p := range packs {
		inOld[p.id] = true
	}
	for name, ids := range idxFiles {
		gone := slices.ContainsFunc(ids, func(id crypto.ID) bool { return live[id] == nil && inOld[id] })
		fresh := slices.ContainsFunc(ids, func(id crypto.ID) bool { return !inOld[id] })
		if fresh { // written in step 1
			continue
		}
		if gone || small > 20 && len(ids) < smallIndex {
			oldIndex = append(oldIndex, name)
			for _, id := range ids {
				if p := live[id]; p != nil {
					moved = append(moved, p)
					delete(live, id) // the same pack in two index objects moves once
				}
			}
		}
	}
	for part := range slices.Chunk(moved, 4096) {
		if _, err := r.putMeta(ctx, "index", "index", encodePacks(part)); err != nil {
			return nil, err
		}
	}

	// 3. Record the trash before anything disappears from the index.
	if err := held.check(ctx); err != nil {
		return nil, err
	}
	trashedNow := append(slices.Clone(dump), repack...)
	for i, p := range trashedNow {
		c := *p
		c.trashed = now.Unix()
		trashedNow[i] = &c
	}
	for part := range slices.Chunk(trashedNow, 4096) {
		if _, err := r.putMeta(ctx, "trash", "trash", encodePacks(part)); err != nil {
			return nil, err
		}
	}
	for _, name := range oldIndex {
		if err := r.be.Delete(ctx, "index/"+name); err != nil {
			return nil, err
		}
	}
	// Every pack they may have listed has been looked at, so they are no longer needed.
	for _, key := range idx.damaged {
		if err := r.be.Delete(ctx, key); err != nil {
			return nil, err
		}
	}

	// 4. Really delete what has been in the trash long enough, unless a snapshot
	// appeared that we have not looked at.
	if len(expire) > 0 {
		if err := held.check(ctx); err != nil {
			return nil, err
		}
		names, err := r.listNames(ctx, "snapshots")
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			if !slices.ContainsFunc(snaps, func(s Snapshot) bool { return s.ID == n }) {
				r.warn("a new snapshot appeared during the prune; the final deletion waits for the next run")
				res.PendingPacks += res.DeletedPacks
				res.PendingBytes += res.DeletedBytes
				res.DeletedPacks, res.DeletedBytes = 0, 0
				expire = nil
				break
			}
		}
	}
	prog = Progress{Phase: "deleting", FilesTotal: int64(len(expire))}
	var done []*packInfo
	var delErr error
	for _, p := range expire {
		if delErr = r.be.Delete(ctx, packKey(p.id)); delErr != nil {
			break
		}
		r.cache.remove("packs", p.id.String())
		done = append(done, p)
		prog.FilesDone++
		tick()
	}

	// 5. Drop deleted and recovered packs from the trash records.
	drop := map[crypto.ID]bool{}
	for _, p := range append(done, recover...) {
		drop[p.id] = true
	}
	for name, list := range trFiles {
		rest := slices.DeleteFunc(slices.Clone(list), func(p *packInfo) bool { return drop[p.id] })
		if len(rest) == len(list) {
			continue
		}
		if len(rest) > 0 {
			if _, err := r.putMeta(ctx, "trash", "trash", encodePacks(rest)); err != nil {
				return nil, errors.Join(delErr, err)
			}
		}
		if err := r.be.Delete(ctx, "trash/"+name); err != nil {
			return nil, errors.Join(delErr, err)
		}
	}
	if delErr != nil {
		return nil, fmt.Errorf("deleting old data: %w", delErr)
	}
	if _, err = r.loadIndex(ctx, true); err == nil {
		r.updateMaps(ctx)
		r.tidyNames(ctx, snaps)
	}
	return res, err
}

// worthRepacking decides whether rewriting a pack pays for itself within a year.
func (r *Repo) worthRepacking(p *packInfo, used int64, o PruneOptions, now time.Time) bool {
	header := int64(len(p.blobs)*packEntrySize + crypto.Overhead + packTrailer)
	waste := int64(p.size) - used - header
	if waste <= 0 {
		return false
	}
	if p.kind == crypto.Tree { // cached locally anyway, and small
		return waste > int64(p.size)/4
	}
	if waste < int64(p.size)/10 {
		return false
	}
	// The provider bills the old pack until its minimum duration ends anyway.
	early := max(0, o.MinRetention-now.Sub(time.Unix(p.created, 0)))
	const month = 730 * time.Hour
	gb := func(n int64) float64 { return float64(n) / 1e9 }
	months := 12 - float64(early)/float64(month)
	saving := gb(waste) * o.StorageUSDPerGBMonth * months
	cost := gb(used)*o.EgressUSDPerGB + gb(int64(p.size))*o.StorageUSDPerGBMonth*float64(o.Grace)/float64(month)
	if o.StorageUSDPerGBMonth == 0 && o.EgressUSDPerGB == 0 {
		return waste > int64(p.size)/2 // no prices known: a plain threshold
	}
	return saving > cost
}

func (r *Repo) copyLive(s *saver, idx *index, p *packInfo, used map[crypto.ID]struct{}) error {
	data, err := r.be.Get(s.ctx, packKey(p.id), 0, int64(p.size))
	if err != nil {
		return err
	}
	type blob struct {
		id crypto.ID
		p  []byte
	}
	var blobs []blob
	for _, b := range p.blobs { // verify everything before copying anything
		if _, ok := used[b.id]; !ok {
			continue
		}
		plain, err := r.openBlob(p.kind, b, data[b.offset:b.offset+b.length])
		if err != nil {
			return err
		}
		blobs = append(blobs, blob{b.id, plain})
	}
	for _, b := range blobs {
		if err := s.saveAs(p.kind, b.id, b.p); err != nil {
			return err
		}
	}
	return nil
}

// ---- check ----

// checkBudget limits how much Check and Prune download beyond what was asked for.
const checkBudget = 1 << 30

// Check verifies that every snapshot can be restored: every directory listing
// is readable at the provider, and every piece of every file is indexed and
// present there. With ReadData it also downloads and authenticates file contents.
// Packs that turn out damaged are marked, and the next backup replaces what it
// can. What can be repaired on the spot is.
func (r *Repo) Check(ctx context.Context, o CheckOptions) (*CheckResult, error) {
	start := r.now()
	prog := Progress{Phase: "checking the structure"}
	tick := func() {
		if o.Progress != nil {
			o.Progress(prog)
		}
	}
	tick()
	res := &CheckResult{Problems: []string{}}
	problem := func(format string, a ...any) {
		if len(res.Problems) < maxRecordedErrors {
			res.Problems = append(res.Problems, fmt.Sprintf(format, a...))
		}
	}
	// Snapshots first: whatever they need was indexed before they were written.
	snaps, unreadable, err := r.readSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	for id, why := range unreadable {
		problem("snapshot %s is lost: %v", id, why)
	}
	res.Snapshots = len(snaps)
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return nil, err
	}
	garbage, err := r.addLoose(ctx, idx, have)
	if err != nil {
		return nil, err
	}
	// Everything above may have come from the local cache. What counts in a
	// disaster is the provider's copy.
	if err := r.checkMeta(ctx, problem); err != nil {
		return nil, err
	}
	used, _, err := r.used(ctx, idx, snaps, true, func() { prog.FilesDone++; tick() })
	if err != nil {
		return nil, err
	}

	needed := map[*packInfo]bool{} // packs that must be sound
	for id := range used {
		if refs := idx.find(id); len(refs) > 0 {
			needed[refs[0].pack] = true
		}
	}
	bad := map[crypto.ID]bool{} // packs
	repaired := func(p *packInfo, was string) bool {
		if !r.putBack(ctx, p) {
			return false
		}
		have[p.id] = int64(p.size)
		res.Repaired = append(res.Repaired, fmt.Sprintf("object %s was %s; it was replaced from this computer's copy", packKey(p.id), was))
		return true
	}
	packs := idx.all()
	var doubtful, trees, data []*packInfo
	for _, p := range packs {
		size, ok := have[p.id]
		if (!ok || size != int64(p.size)) && !(p.live() && repaired(p, "missing or truncated")) {
			bad[p.id] = true
			if p.live() && !ok {
				problem("object %s is missing at the provider", packKey(p.id))
			} else if p.live() {
				problem("object %s has %d bytes instead of %d", packKey(p.id), size, p.size)
			}
			continue
		}
		if p.live() {
			res.Packs++
		}
		switch {
		case p.trashed < 0 && needed[p]:
			doubtful = append(doubtful, p)
		case p.trashed < 0:
			bad[p.id] = true
		case !p.live() && !needed[p]:
		case p.kind == crypto.Tree:
			trees = append(trees, p)
		default:
			data = append(data, p)
		}
	}
	res.Blobs, _ = idx.count()

	sound, err := r.recheck(ctx, doubtful)
	if err != nil {
		return nil, err
	}
	for _, p := range doubtful {
		bad[p.id] = !sound[p]
	}
	sel := sample(trees, checkBudget)
	if o.ReadData && o.SampleBytes > 0 {
		sel = append(sel, sample(data, o.SampleBytes)...)
	} else if o.ReadData {
		sel = append(trees, data...)
	}
	err = r.readPacks(ctx, sel, res, &prog, tick, func(p *packInfo, err error) {
		switch {
		case !isDamage(err):
			problem("object %s could not be downloaded: %v", packKey(p.id), err)
		case !repaired(p, "damaged"):
			bad[p.id] = true
			problem("object %s is damaged: %v", packKey(p.id), err)
		}
	})
	if err != nil {
		return nil, err
	}

	// Walk every snapshot last, so that damage is reported by file name.
	prog = Progress{Phase: "checking files", FilesTotal: 0}
	good := func(id crypto.ID) *packInfo {
		for _, ref := range idx.find(id) {
			if !bad[ref.pack.id] {
				return ref.pack
			}
		}
		return nil
	}
	adopt := map[*packInfo]bool{} // needed, but in no index object
	for id := range used {
		if p := good(id); p != nil && p.loose {
			adopt[p] = true
		}
	}
	res.OrphanPacks = len(garbage) - len(adopt)
	for _, p := range packs {
		if p.loose {
			res.OrphanPacks++
		}
	}
	seen := map[crypto.ID]bool{}
	damaged := map[string]bool{}
	var visit func(s *Snapshot, dir string, id crypto.ID) error
	visit = func(s *Snapshot, dir string, id crypto.ID) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := r.loadTree(ctx, idx, id)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			problem("snapshot %s: folder %s cannot be read: %v", s.ID[:min(8, len(s.ID))], dir, err)
			return nil
		}
		for _, n := range t.Nodes {
			p := path.Join(dir, n.name())
			switch n.Type {
			case TypeDir:
				if err := visit(s, p, n.Subtree); err != nil {
					return err
				}
			case TypeFile:
				prog.FilesDone++
				broken := slices.ContainsFunc(n.Content, func(id crypto.ID) bool { return good(id) == nil })
				if !broken {
					_, err := r.offsets(ctx, idx, n)
					broken = err != nil
				}
				if broken && !damaged[p] {
					damaged[p] = true
					if len(res.DamagedFiles) < maxRecordedErrors {
						res.DamagedFiles = append(res.DamagedFiles, p)
					}
				}
			}
		}
		tick()
		return nil
	}
	for i := range snaps {
		if err := visit(&snaps[i], "/", snaps[i].Tree); err != nil {
			return nil, err
		}
	}
	if len(damaged) > 0 {
		problem("%d files cannot be restored completely", len(damaged))
	}
	if len(adopt) > 0 {
		if _, err := r.putMeta(ctx, "index", "index", encodePacks(slices.Collect(maps.Keys(adopt)))); err != nil {
			problem("%d stored objects are missing from the index: %v", len(adopt), err)
		} else {
			res.Repaired = append(res.Repaired, fmt.Sprintf("%d stored objects were missing from the index; they were added again", len(adopt)))
		}
	}
	var mark []*packInfo
	for _, p := range packs {
		if bad[p.id] && p.live() {
			mark = append(mark, p)
		}
	}
	if len(mark) > 0 {
		if err := r.quarantine(ctx, idx, mark); err != nil {
			r.warn("could not mark the damaged objects: %v", err)
		}
	}
	res.Duration = r.now().Sub(start)
	return res, nil
}

// sample picks random packs of about the given total size.
func sample(packs []*packInfo, size int64) []*packInfo {
	var sel []*packInfo
	total := int64(0)
	for _, i := range rand.Perm(len(packs)) {
		if n := int64(packs[i].size); len(sel) == 0 || total+n <= size {
			sel = append(sel, packs[i])
			total += n
		}
	}
	return sel
}

// recheck downloads quarantined packs and returns those that are in order.
func (r *Repo) recheck(ctx context.Context, packs []*packInfo) (map[*packInfo]bool, error) {
	sound := map[*packInfo]bool{}
	var mu sync.Mutex
	sel := sample(packs, checkBudget)
	err := parallel(ctx, len(sel), 4, func(ctx context.Context, i int) error {
		if err := r.verifyPack(ctx, sel[i]); err == nil {
			mu.Lock()
			sound[sel[i]] = true
			mu.Unlock()
		}
		return ctx.Err()
	})
	return sound, err
}

// checkMeta reads every metadata object from the provider, bypassing the cache.
func (r *Repo) checkMeta(ctx context.Context, problem func(string, ...any)) error {
	type object struct{ purpose, dir, name string }
	objs := []object{{"config", "", configKey}}
	for _, d := range [][2]string{{"index", "index"}, {"trash", "trash"}, {"snapshot", "snapshots"}} {
		names, err := r.listNames(ctx, d[1])
		if err != nil {
			return err
		}
		for _, n := range names {
			objs = append(objs, object{d[0], d[1] + "/", n})
		}
	}
	var mu sync.Mutex
	err := parallel(ctx, len(objs), 8, func(ctx context.Context, i int) error {
		o := objs[i]
		b, err := r.be.Get(ctx, o.dir+o.name, 0, -1)
		if err == nil {
			_, err = r.keys.OpenMeta(o.purpose, o.name, b)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !(errors.Is(err, storage.ErrNotExist) && o.name != configKey) {
			mu.Lock()
			problem("object %s cannot be read back: %v", o.dir+o.name, err)
			mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return err
	}
	slots, err := loadSlots(ctx, r.be)
	if err != nil {
		return err
	}
	human := 0
	for _, s := range slots {
		info, err := s.Describe(r.keys)
		if errors.Is(err, crypto.ErrSlotDamaged) {
			problem("the key %q no longer opens this backup, because the provider's copy is damaged; remove it and add a new one", info.Label)
		} else if err == nil && s.Kind != crypto.SlotDevice {
			human++
		}
	}
	if human == 0 {
		problem("no passphrase or recovery key opens this backup any more; add one now, while this computer still has access")
	}
	return nil
}

// readPacks downloads and verifies packs, and calls failed for those that are
// damaged or cannot be read.
func (r *Repo) readPacks(ctx context.Context, sel []*packInfo, res *CheckResult, prog *Progress, tick func(),
	failed func(*packInfo, error)) error {
	total := int64(0)
	for _, p := range sel {
		total += int64(p.size)
	}
	*prog = Progress{Phase: "reading data", BytesTotal: total, FilesTotal: int64(len(sel))}
	type outcome struct {
		p   *packInfo
		err error
	}
	results := make(chan outcome)
	errc := make(chan error, 1)
	go func() {
		errc <- parallel(ctx, len(sel), 4, func(ctx context.Context, i int) error {
			err := r.verifyPack(ctx, sel[i])
			if ctx.Err() != nil {
				return ctx.Err()
			}
			results <- outcome{sel[i], err}
			return nil
		})
		close(results)
	}()
	for out := range results {
		if out.err != nil {
			failed(out.p, out.err)
		}
		res.PacksRead++
		res.BytesRead += int64(out.p.size)
		prog.FilesDone++
		prog.BytesDone += int64(out.p.size)
		tick()
	}
	return <-errc
}

// damage marks content that arrived and is wrong, as opposed to a failed download.
type damage struct{ error }

func (d damage) Unwrap() error { return d.error }

func isDamage(err error) bool {
	var d damage
	return errors.As(err, &d) || errors.Is(err, storage.ErrNotExist)
}

func (r *Repo) verifyPack(ctx context.Context, p *packInfo) error {
	data, err := r.be.Get(ctx, packKey(p.id), 0, -1)
	if err != nil {
		return err
	}
	got, err := parsePack(r.keys, data)
	if err != nil {
		return damage{err}
	}
	if got.id != p.id {
		return damage{errors.New("its checksum does not match")}
	}
	if !slices.Equal(got.blobs, p.blobs) {
		return damage{errors.New("its contents differ from the index")}
	}
	for _, b := range p.blobs {
		if _, err := r.openBlob(p.kind, b, data[b.offset:b.offset+b.length]); err != nil {
			return damage{fmt.Errorf("blob %s: %w", b.id.Short(), err)}
		}
	}
	return nil
}
