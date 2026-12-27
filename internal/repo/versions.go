package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// ---- which versions to keep ----

// Forget applies a retention policy per host and set of sources. Data is freed by Prune.
func (r *Repo) Forget(ctx context.Context, p Policy, o ForgetOptions) (*ForgetResult, error) {
	if p.Within < 0 {
		return nil, errors.New("the retention period is negative")
	}
	if !o.DryRun {
		// Next to a backup this would be harmless, but not next to a prune.
		c, held, err := r.lock(ctx, lockShared)
		if err != nil {
			return nil, err
		}
		defer held.release()
		ctx = c
	}
	now, err := r.deletionTime()
	if err != nil {
		return nil, err
	}
	snaps, err := r.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	if o.Host != "" {
		snaps = slices.DeleteFunc(snaps, func(s Snapshot) bool { return s.Host != o.Host })
	}
	res := applyPolicy(snaps, p, now)
	if o.DryRun || len(res.Remove) == 0 {
		return res, nil
	}
	ids := make([]string, len(res.Remove))
	for i, s := range res.Remove {
		ids[i] = s.ID
	}
	return res, r.RemoveSnapshots(ctx, ids)
}

// applyPolicy decides about snapshots in any order.
func applyPolicy(snaps []Snapshot, p Policy, now time.Time) *ForgetResult {
	res := &ForgetResult{Keep: []Snapshot{}, Remove: []Snapshot{}}
	snaps = slices.Clone(snaps)
	sortSnapshots(snaps, now)
	groups := map[string][]Snapshot{}
	var order []string
	for _, s := range snaps {
		if fromFuture(&s, now) {
			// Nobody knows how old it is. It stays until its date has come, and
			// must not pass for the newest one of its group.
			res.Keep = append(res.Keep, s)
			continue
		}
		k := s.Host + "\x00" + strings.Join(s.Sources, "\x00")
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], s)
	}
	for _, k := range order {
		g := groups[k]
		keep := make([]bool, len(g))
		complete := func(i int) { // the newest complete one from i on
			for ; i < len(g); i++ {
				if !g[i].Partial() {
					keep[i] = true
					return
				}
			}
		}
		keep[0] = true
		complete(0)
		rule := func(n int, bucket func(t time.Time) string) { // n < 0: no limit
			last, whole := "", true
			for i := range g {
				b := bucket(g[i].Time.Local())
				if b != last {
					if n == 0 {
						return
					}
					keep[i], last, whole = true, b, !g[i].Partial()
					n--
				} else if !whole && !g[i].Partial() {
					keep[i], whole = true, true // it may hold what the later ones missed
				}
			}
		}
		for i := range g {
			if i < p.Last || p.Last < 0 || p.IsZero() || g[i].Pinned ||
				p.Within > 0 && i > 0 && now.Sub(g[i-1].Time) < p.Within || // that is when it was replaced
				slices.ContainsFunc(g[i].Tags, func(t string) bool { return slices.Contains(p.Tags, t) }) {
				keep[i] = true
			}
		}
		rule(p.Hourly, func(t time.Time) string { return t.Format("2006-01-02 15 -0700") })
		rule(p.Daily, func(t time.Time) string { return t.Format("2006-01-02") })
		rule(p.Weekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprint(y, "-", w) })
		rule(p.Monthly, func(t time.Time) string { return t.Format("2006-01") })
		rule(p.Yearly, func(t time.Time) string { return t.Format("2006") })
		for i := range g {
			if keep[i] {
				res.Keep = append(res.Keep, g[i])
			} else {
				res.Remove = append(res.Remove, g[i])
			}
		}
	}
	return res
}

// Pin keeps a snapshot whatever the policy says, or stops doing so.
func (r *Repo) Pin(ctx context.Context, id string, on bool) error {
	s, err := r.Snapshot(ctx, id)
	if err != nil {
		return err
	}
	return r.pin(ctx, s.ID, on)
}

// pin works with an object of its own. Snapshots never change, so other
// computers and processes would not notice if it did.
func (r *Repo) pin(ctx context.Context, id string, on bool) error {
	if !on {
		return r.be.Delete(ctx, "pins/"+id)
	}
	host, _ := os.Hostname()
	js, err := json.Marshal(struct {
		Time time.Time `json:"time"`
		Host string    `json:"host"`
	}{r.now().UTC(), host})
	if err != nil {
		return err
	}
	return r.be.Put(ctx, "pins/"+id, r.keys.SealMeta("pin", id, js))
}

// dropPins deletes the pins of snapshots that are gone and will not come back.
func (r *Repo) dropPins(ctx context.Context) error {
	pins, err := r.listNames(ctx, "pins")
	if err != nil || len(pins) == 0 {
		return err
	}
	snaps, err := r.listNames(ctx, "snapshots")
	if err != nil {
		return err
	}
	recs, err := r.removals(ctx)
	if err != nil {
		return err
	}
	for _, id := range pins {
		gone := false // rather than vanished
		for _, rec := range recs {
			_, old := rec.Old[id]
			gone = gone || old
		}
		if gone && !slices.Contains(snaps, id) {
			if err := r.be.Delete(ctx, "pins/"+id); err != nil {
				return err
			}
		}
	}
	return nil
}

// putSnapshot stores a snapshot under the ID it already has.
func (r *Repo) putSnapshot(ctx context.Context, s *Snapshot) error {
	s.Pinned = false // see readSnapshots
	js, err := json.Marshal(s)
	if err != nil {
		return err
	}
	sealed := r.keys.SealMeta("snapshot", s.ID, js)
	if err := r.be.Put(ctx, "snapshots/"+s.ID, sealed); err != nil {
		return err
	}
	r.cache.put("snapshots", s.ID, sealed)
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	r.snaps[s.ID] = s
	delete(r.badSnaps, s.ID)
	return nil
}

// ---- removing snapshots, and changing one's mind ----

// removal is stored under removed/ before snapshots are deleted. It lets them be
// brought back while their data is still in the trash, and proves to the other
// computers that they were deleted on purpose. Whoever has access to the storage
// but not the key cannot make one.
type removal struct {
	Time      time.Time         `json:"time"`
	Host      string            `json:"host"`
	Snapshots []Snapshot        `json:"snapshots"`
	Replaced  map[string]string `json:"replaced,omitempty"` // snapshot -> the one made from it, see Strip
	// Old is all that is left of removals after removalKept, which one record
	// holds together: the time each snapshot was removed.
	Old map[string]time.Time `json:"old,omitempty"`
}

const (
	// removalKept is how long removals are stored as they are.
	removalKept = 35 * 24 * time.Hour
	// removalKnown is how long it is known that a snapshot was removed on
	// purpose. A computer or a copy that was away for longer cannot tell.
	removalKnown = 3 * 365 * 24 * time.Hour
)

func (rec *removal) explains(id string) bool {
	_, ok := rec.Old[id]
	return ok || slices.ContainsFunc(rec.Snapshots, func(s Snapshot) bool { return s.ID == id })
}

// RemoveSnapshots deletes the given snapshots (full IDs). It refuses to delete
// the last one. RestoreRemoved brings them back until Prune has deleted their data.
func (r *Repo) RemoveSnapshots(ctx context.Context, ids []string) error {
	return r.removeSnapshots(ctx, ids, nil)
}

func (r *Repo) removeSnapshots(ctx context.Context, ids []string, replaced map[string]string) error {
	readable, bad, err := r.readSnapshots(ctx)
	if err != nil {
		return err
	}
	all, left := slices.Collect(maps.Keys(bad)), 0
	host, _ := os.Hostname()
	rec := removal{Time: r.now().UTC(), Host: host, Replaced: replaced}
	for _, s := range readable {
		all = append(all, s.ID)
		if slices.Contains(ids, s.ID) {
			rec.Snapshots = append(rec.Snapshots, s)
		} else {
			left++
		}
	}
	if left == 0 && len(readable) > 0 {
		return errors.New("this would delete the last snapshot; to stop using the backup, delete it at the provider")
	}
	for _, id := range ids {
		if !slices.Contains(all, id) {
			return fmt.Errorf("snapshot %s: %w", id, ErrNotFound)
		}
		if bad[id] != nil {
			rec.Snapshots = append(rec.Snapshots, Snapshot{ID: id})
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := r.putRemoval(ctx, rec); err != nil {
		return fmt.Errorf("recording what gets deleted: %w", err)
	}
	for _, id := range ids {
		if err := r.be.Delete(ctx, "snapshots/"+id); err != nil {
			return err
		}
		r.cache.remove("snapshots", id)
		r.snapMu.Lock()
		delete(r.snaps, id)
		r.snapMu.Unlock()
	}
	return nil
}

func (r *Repo) putRemoval(ctx context.Context, rec removal) error {
	js, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = r.putMeta(ctx, "removed", "removed", js)
	return err
}

// removals reads the records by object name. Damaged ones are left out.
func (r *Repo) removals(ctx context.Context) (map[string]*removal, error) {
	names, err := r.listNames(ctx, "removed")
	if err != nil {
		return nil, err
	}
	recs := make([]*removal, len(names))
	err = parallel(ctx, len(names), 8, func(ctx context.Context, i int) error {
		b, err := r.loadMeta(ctx, "removed", "removed", names[i])
		if isDamage(err) {
			return nil
		} else if err != nil {
			return err
		}
		rec := new(removal)
		if json.Unmarshal(b, rec) == nil {
			recs[i] = rec
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !r.readOnly {
		r.cache.keep("removed", names)
	}
	out := map[string]*removal{}
	for i, rec := range recs {
		if rec != nil {
			out[names[i]] = rec
		}
	}
	return out, nil
}

// dropRemovals shortens records that are too old to bring anything back, and
// finishes what a crash of RestoreRemoved left undone.
func (r *Repo) dropRemovals(ctx context.Context, now time.Time) error {
	recs, err := r.removals(ctx)
	if err != nil {
		return err
	}
	names, err := r.listNames(ctx, "snapshots")
	if err != nil {
		return err
	}
	stored := func(id string) bool { _, ok := slices.BinarySearch(names, id); return ok }
	changed := false
	for name, rec := range recs {
		// The snapshots of a new record may be about to be deleted.
		if now.Sub(rec.Time) > clockSlack && (slices.ContainsFunc(rec.Snapshots, func(s Snapshot) bool { return stored(s.ID) }) ||
			slices.ContainsFunc(slices.Collect(maps.Keys(rec.Old)), stored)) {
			if err := r.withdraw(ctx, name, rec, stored); err != nil {
				return err
			}
			changed = true
		}
	}
	if changed {
		if recs, err = r.removals(ctx); err != nil {
			return err
		}
	}
	return r.mergeRemovals(ctx, now, recs)
}

func (r *Repo) mergeRemovals(ctx context.Context, now time.Time, recs map[string]*removal) error {
	host, _ := os.Hostname()
	merged := removal{Time: now.UTC(), Host: host, Old: map[string]time.Time{}}
	var names []string
	expired := false
	add := func(id string, t time.Time) {
		if now.Sub(t) < removalKnown {
			merged.Old[id] = t
		} else {
			expired = true
		}
	}
	for name, rec := range recs {
		if rec.Old == nil && now.Sub(rec.Time) < removalKept {
			continue
		}
		names = append(names, name)
		for _, s := range rec.Snapshots {
			add(s.ID, rec.Time)
		}
		for id, t := range rec.Old {
			add(id, t)
		}
	}
	if len(names) == 0 || len(names) == 1 && recs[names[0]].Old != nil && !expired {
		return nil
	}
	if len(merged.Old) > 0 {
		if err := r.putRemoval(ctx, merged); err != nil {
			return err
		}
	}
	for _, name := range names {
		if err := r.be.Delete(ctx, "removed/"+name); err != nil {
			return err
		}
		r.cache.remove("removed", name)
	}
	return nil
}

// Unexplained returns those of the given snapshots, which are not stored here
// any more, that nobody removed on purpose.
func (r *Repo) Unexplained(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	recs, err := r.removals(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		for _, rec := range recs {
			if rec.explains(id) {
				return true
			}
		}
		return false
	}), nil
}

// LetGo records that snapshots which vanished are not wanted any more.
func (r *Repo) LetGo(ctx context.Context, ids []string) error {
	host, _ := os.Hostname()
	rec := removal{Time: r.now().UTC(), Host: host, Old: map[string]time.Time{}}
	for _, id := range ids {
		rec.Old[id] = rec.Time
	}
	return r.putRemoval(ctx, rec)
}

// Adopt brings snapshots that are gone here back from another place that holds
// the same repository.
func (r *Repo) Adopt(ctx context.Context, from storage.Backend, ids []string, progress func(Progress)) error {
	ctx, held, err := r.lock(ctx, lockShared) // or a prune would take the data for garbage
	if err != nil {
		return err
	}
	defer held.release()
	sizes := func(b storage.Backend, dir string) (map[string]int64, error) {
		out := map[string]int64{}
		return out, b.List(ctx, dir, func(i storage.Info) error { out[i.Key] = i.Size; return nil })
	}
	p := Progress{Phase: "copying"}
	var todo [][]string
	for _, dir := range []string{"data/", "index/"} { // nothing before what it refers to
		theirs, err := sizes(from, dir)
		if err != nil {
			return fmt.Errorf("listing the copy: %w", err)
		}
		ours, err := sizes(r.be, dir)
		if err != nil {
			return err
		}
		var keys []string
		for key, n := range theirs {
			if have, ok := ours[key]; !ok || have != n {
				keys = append(keys, key)
				p.FilesTotal++
				p.BytesTotal += n
			}
		}
		slices.Sort(keys)
		todo = append(todo, keys)
	}
	var mu sync.Mutex
	for _, keys := range todo {
		err := parallel(ctx, len(keys), 4, func(ctx context.Context, i int) error {
			b, err := from.Get(ctx, keys[i], 0, -1)
			if err != nil {
				return fmt.Errorf("reading the copy: %w", err)
			}
			if err := r.be.Put(ctx, keys[i], b); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			p.FilesDone++
			p.BytesDone += int64(len(b))
			p.BytesUploaded = p.BytesDone
			if progress != nil {
				progress(p)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return err
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		b, err := from.Get(ctx, "snapshots/"+id, 0, -1)
		if err != nil {
			return fmt.Errorf("reading the copy: %w", err)
		}
		js, err := r.keys.OpenMeta("snapshot", id, b)
		s := new(Snapshot)
		if err == nil {
			err = json.Unmarshal(js, s)
		}
		if err != nil {
			return fmt.Errorf("snapshot %s is damaged in the copy: %w", id, err)
		}
		s.ID = id
		if err := r.whole(ctx, idx, have, s); err != nil {
			return fmt.Errorf("the backup of %s cannot be brought back from the copy: %w", clockTime(s.Time), err)
		}
		if err := held.check(ctx); err != nil {
			return err
		}
		if err := r.putSnapshot(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// Removed is a snapshot that was deleted and may still be brought back.
type Removed struct {
	Snapshot  Snapshot  `json:"snapshot"`
	RemovedAt time.Time `json:"removed_at"`
	RemovedBy string    `json:"removed_by"` // the computer
	Replaced  bool      `json:"replaced"`   // by one without some files, see Strip
	// Until is when the next prune may delete its data for good.
	Until time.Time `json:"until"`
}

// RemovedSnapshots lists the snapshots that RestoreRemoved can bring back,
// newest first, given the grace period that Prune is run with.
func (r *Repo) RemovedSnapshots(ctx context.Context, grace time.Duration) ([]Removed, error) {
	if grace == 0 {
		grace = defaultGrace
	}
	present, err := r.listNames(ctx, "snapshots")
	if err != nil {
		return nil, err
	}
	recs, err := r.removals(ctx)
	if err != nil {
		return nil, err
	}
	latest := map[string]Removed{} // an interrupted removal can leave a second record
	for _, rec := range recs {
		until := rec.Time.Add(min(grace, removalKept))
		if !until.After(r.now()) {
			continue
		}
		for _, s := range rec.Snapshots {
			if s.Tree != (crypto.ID{}) && !slices.Contains(present, s.ID) && !latest[s.ID].RemovedAt.After(rec.Time) {
				latest[s.ID] = Removed{Snapshot: s, RemovedAt: rec.Time, RemovedBy: rec.Host, Replaced: rec.Replaced[s.ID] != "", Until: until}
			}
		}
	}
	out := slices.AppendSeq([]Removed{}, maps.Values(latest))
	slices.SortFunc(out, func(a, b Removed) int { return b.Snapshot.Time.Compare(a.Snapshot.Time) })
	return out, nil
}

// RestoreRemoved brings deleted snapshots back and pins them, as the policy would
// delete them again. It fails for those whose data is already gone.
func (r *Repo) RestoreRemoved(ctx context.Context, ids []string) error {
	ctx, held, err := r.lock(ctx, lockShared) // so that no prune runs
	if err != nil {
		return err
	}
	defer held.release()
	recs, err := r.removals(ctx)
	if err != nil {
		return err
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return err
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		// The newest record tells how it went. An older one can be left from a
		// removal that was interrupted before it came to this snapshot.
		var rec *removal
		var s Snapshot
		for _, c := range recs {
			j := slices.IndexFunc(c.Snapshots, func(s Snapshot) bool { return s.ID == id })
			if j >= 0 && (rec == nil || c.Time.After(rec.Time) || c.Time.Equal(rec.Time) && c.Replaced[id] == "") {
				rec, s = c, c.Snapshots[j]
			}
		}
		if rec == nil {
			return fmt.Errorf("deleted snapshot %s: %w", id, ErrNotFound)
		}
		if s.Tree == (crypto.ID{}) {
			return fmt.Errorf("snapshot %s was damaged when it was deleted", id)
		}
		if err := r.whole(ctx, idx, have, &s); err != nil {
			return fmt.Errorf("the backup of %s cannot be brought back: %w", clockTime(s.Time), err)
		}
		if err := held.check(ctx); err != nil {
			return err
		}
		if err := r.pin(ctx, id, true); err != nil {
			return err
		}
		if err := r.putSnapshot(ctx, &s); err != nil {
			return err
		}
		if by := rec.Replaced[id]; by != "" {
			if err := r.RemoveSnapshots(ctx, []string{by}); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		for name, rec := range recs {
			if rec.explains(id) {
				if err := r.withdraw(ctx, name, rec, func(s string) bool { return s == id }); err != nil {
					return err
				}
			}
		}
		if recs, err = r.removals(ctx); err != nil {
			return err
		}
	}
	return nil
}

// withdraw takes snapshots that are back out of a record. If they vanish one
// day, it must not explain that.
func (r *Repo) withdraw(ctx context.Context, name string, rec *removal, back func(id string) bool) error {
	rest := *rec
	rest.Snapshots = slices.DeleteFunc(slices.Clone(rec.Snapshots), func(s Snapshot) bool { return back(s.ID) })
	rest.Old = maps.Clone(rec.Old)
	maps.DeleteFunc(rest.Old, func(id string, _ time.Time) bool { return back(id) })
	if len(rest.Snapshots)+len(rest.Old) > 0 {
		if err := r.putRemoval(ctx, rest); err != nil {
			return err
		}
	}
	if err := r.be.Delete(ctx, "removed/"+name); err != nil {
		return err
	}
	r.cache.remove("removed", name)
	return nil
}

// whole makes sure that everything a snapshot needs is stored; have is the
// result of listPacks.
func (r *Repo) whole(ctx context.Context, idx *index, have map[crypto.ID]int64, s *Snapshot) error {
	used, _, err := r.used(ctx, idx, []Snapshot{*s}, false, nil)
	if err != nil {
		return err
	}
	for id := range used {
		if !slices.ContainsFunc(idx.find(id), func(ref blobRef) bool { return have[ref.pack.id] == int64(ref.pack.size) }) {
			return errors.New("some of its data is no longer stored")
		}
	}
	return nil
}

// ---- snapshots that something else deleted ----

// Vanished tells that snapshots were deleted at the provider by something else
// than Stowaway: by hand, by a cleanup rule, or by somebody who got in.
type Vanished struct {
	Count int `json:"count"`
	Back  int `json:"back"` // put back from this computer's copy, with all their data
}

const lastLook = "last-look"

// findVanished compares the names of the stored snapshots with those this
// computer knew. One that is gone without a record of its removal is put back,
// if its data is still there. It returns the names of those.
func (r *Repo) findVanished(ctx context.Context, names []string) ([]string, error) {
	if r.cache == nil || r.readOnly {
		return nil, nil
	}
	now, seen := r.now(), time.Time{}
	if b, ok := r.cache.get(".", lastLook); ok {
		seen.UnmarshalText(b)
	}
	looked := func() {
		if d := now.Sub(seen); d > time.Hour || d < 0 {
			b, _ := now.UTC().MarshalText()
			r.cache.put(".", lastLook, b)
		}
	}
	gone := slices.DeleteFunc(r.cache.names("snapshots"), func(id string) bool { return slices.Contains(names, id) })
	if len(gone) == 0 || now.Sub(seen) > removalKnown-30*24*time.Hour || seen.After(now.Add(clockLimit)) {
		looked()
		return nil, nil // or it was too long ago to tell
	}
	recs, err := r.removals(ctx)
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		gone = slices.DeleteFunc(gone, rec.explains)
	}
	var lost []*Snapshot
	var back []string
	for _, id := range gone {
		b, _ := r.cache.get("snapshots", id)
		js, err := r.keys.OpenMeta("snapshot", id, b)
		s := new(Snapshot)
		if err != nil || json.Unmarshal(js, s) != nil {
			continue // damaged on this disk
		}
		s.ID = id
		if _, err := r.be.Stat(ctx, "snapshots/"+id); err == nil {
			back = append(back, id) // only the listing lacks it
		} else if !errors.Is(err, storage.ErrNotExist) {
			return nil, err
		} else {
			lost = append(lost, s)
		}
	}
	if len(lost) == 0 {
		looked()
		return back, nil
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return nil, err
	}
	v := Vanished{Count: len(lost)}
	for _, s := range lost {
		err := r.whole(ctx, idx, have, s)
		if err == nil {
			err = r.putSnapshot(ctx, s)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			r.warn("the backup of %s was deleted by something else than Stowaway and cannot be put back: %v", clockTime(s.Time), err)
			continue
		}
		back = append(back, s.ID)
		v.Back++
	}
	r.warn("%d backups had been deleted by something else than Stowaway; %d of them were put back", v.Count, v.Back)
	if r.onVanish != nil {
		r.onVanish(v)
	}
	looked()
	return back, nil
}
