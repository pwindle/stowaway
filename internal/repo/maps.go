package repo

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// A map says where blobs are, like the index, but it can be read in small parts:
// opening one folder takes a few requests of some KB, not the whole index. That is
// for devices that look at a backup without keeping its index, such as a phone.
//
// Maps are made from the index and hold nothing of their own. Whatever is wrong
// with one, or missing from it, the index decides. Nothing is ever deleted because
// of what a map says.
//
//	"SWMP" version(1) | uint32 length of the sealed header | sealed header | sealed block...
//	header: uint32 n, n index IDs (16) | uint32 n, n blocks: kind(1) | first(16) | uint32 entries
//	pack block:  SHA-256(32) | uint32 size
//	blob block:  start of the blob ID(16) | uint32 pack | uint32 offset | uint32 sealed | uint32 plaintext
//
// Blocks follow each other in the order of the header. Those of kind 'p' list the
// packs; those of kind 't' and 'd' the blobs of that kind, sorted by ID.
const (
	mapMagic     = "SWMP\x01"
	mapDir       = "maps"
	mapEntry     = 32
	mapPack      = 36
	mapPerBlock  = 2048        // 64 KiB of blobs
	mapWhole     = 512 << 10   // smaller maps are read at once
	mapFirstRead = 64 << 10    // of the others, enough for most headers
	mapMaxHeader = 64 << 20    // far more than any backup needs
	mapSmall     = mapPerBlock // maps with fewer blobs are always merged
	mapSeen      = 32 << 20    // bytes of listings kept in memory
)

type mapBlock struct {
	kind  byte
	first [16]byte
	count int
	off   int64
	size  int64 // sealed

	mu   sync.Mutex
	data []byte // once read
}

// mapFile is an open map. It is safe for concurrent use.
type mapFile struct {
	name   string
	whole  []byte   // the object, if it is small
	covers []string // the index objects it was made from
	blocks []*mapBlock
}

func (m *mapFile) blobs() (n int) {
	for _, b := range m.blocks {
		if b.kind != 'p' {
			n += b.count
		}
	}
	return n
}

// errOtherMap is a map in a format that this version does not know.
var errOtherMap = errors.New("the map has an unknown format")

// encodeMap makes the map of some packs. Of a blob that is in several, it lists the best.
func encodeMap(k *crypto.Keys, name string, covers []string, packs []*packInfo) []byte {
	type entry struct {
		id   crypto.ID
		pack uint32
		b    packBlob
		rank int
	}
	var blocks []*mapBlock
	var bodies [][]byte
	add := func(kind byte, first []byte, count int, body []byte) {
		b := &mapBlock{kind: kind, count: count}
		copy(b.first[:], first)
		blocks = append(blocks, b)
		bodies = append(bodies, body)
	}
	for part := range slices.Chunk(packs, mapPerBlock) {
		var body []byte
		for _, p := range part {
			body = append(body, p.id[:]...)
			body = binary.BigEndian.AppendUint32(body, p.size)
		}
		add('p', nil, len(part), body)
	}
	for _, kind := range []crypto.Kind{crypto.Tree, crypto.Data} {
		var all []entry
		for i, p := range packs {
			if p.kind == kind {
				for j, b := range p.blobs {
					all = append(all, entry{b.id, uint32(i), b, blobRef{p, uint32(j)}.rank()})
				}
			}
		}
		slices.SortFunc(all, func(a, b entry) int {
			return cmp.Or(bytes.Compare(a.id[:], b.id[:]), a.rank-b.rank, cmp.Compare(a.pack, b.pack))
		})
		all = slices.CompactFunc(all, func(a, b entry) bool { return a.id == b.id })
		for part := range slices.Chunk(all, mapPerBlock) {
			body := make([]byte, 0, len(part)*mapEntry)
			for _, e := range part {
				body = append(body, e.id[:16]...)
				for _, v := range []uint32{e.pack, e.b.offset, e.b.length, e.b.raw} {
					body = binary.BigEndian.AppendUint32(body, v)
				}
			}
			add(byte(kind), part[0].id[:16], len(part), body)
		}
	}
	head := binary.BigEndian.AppendUint32(nil, uint32(len(covers)))
	for _, c := range covers {
		id, _ := hex.DecodeString(c)
		head = append(head, id...)
	}
	head = binary.BigEndian.AppendUint32(head, uint32(len(blocks)))
	for _, b := range blocks {
		head = append(append(head, b.kind), b.first[:]...)
		head = binary.BigEndian.AppendUint32(head, uint32(b.count))
	}
	sealed := k.SealMeta("map", name, head)
	out := binary.BigEndian.AppendUint32([]byte(mapMagic), uint32(len(sealed)))
	out = append(out, sealed...)
	for i, body := range bodies {
		out = append(out, k.SealMeta("map", blockName(name, i), body)...)
	}
	return out
}

func blockName(name string, i int) string { return fmt.Sprintf("%s.%d", name, i) }

// mapHead is how many bytes the start of a map with its header takes.
func mapHead(b []byte, size int64) (int64, error) {
	if len(b) < len(mapMagic)+4 || string(b[:len(mapMagic)]) != mapMagic {
		return 0, errOtherMap
	}
	n := int64(binary.BigEndian.Uint32(b[len(mapMagic):]))
	end := int64(len(mapMagic)) + 4 + n
	if n > mapMaxHeader || end > size {
		return 0, damage{errors.New("the map is malformed")}
	}
	return end, nil
}

// parseMap reads the start of a map of the given size.
func parseMap(k *crypto.Keys, name string, start []byte, size int64) (*mapFile, error) {
	bad := damage{errors.New("the map is malformed")}
	end, err := mapHead(start, size)
	if err != nil {
		return nil, err
	}
	if end > int64(len(start)) {
		return nil, bad
	}
	h, err := k.OpenMeta("map", name, start[len(mapMagic)+4:end])
	if err != nil {
		return nil, damage{err}
	}
	count := func(each int) (int, bool) {
		if len(h) < 4 {
			return 0, false
		}
		n := int(binary.BigEndian.Uint32(h))
		h = h[4:]
		return n, n <= len(h)/each
	}
	m := &mapFile{name: name}
	n, ok := count(16)
	if !ok {
		return nil, bad
	}
	for ; n > 0; n-- {
		m.covers = append(m.covers, hex.EncodeToString(h[:16]))
		h = h[16:]
	}
	if n, ok = count(21); !ok {
		return nil, bad
	}
	for ; n > 0; n-- {
		b := &mapBlock{kind: h[0], count: int(binary.BigEndian.Uint32(h[17:])), off: end}
		copy(b.first[:], h[1:])
		h = h[21:]
		each := mapEntry
		if b.kind == 'p' {
			each = mapPack
		}
		if b.count == 0 || b.count > mapPerBlock {
			return nil, bad
		}
		b.size = int64(b.count*each + crypto.Overhead)
		end += b.size
		m.blocks = append(m.blocks, b)
	}
	if len(h) != 0 || end != size {
		return nil, bad
	}
	return m, nil
}

// openMap reads the header of a map, or all of it if it is small.
func (r *Repo) openMap(ctx context.Context, name string, size int64) (*mapFile, error) {
	if id, err := hex.DecodeString(name); err != nil || len(id) != 16 {
		return nil, errOtherMap
	}
	parse := func(b []byte) (*mapFile, error) {
		m, err := parseMap(r.keys, name, b, size)
		if err == nil && int64(len(b)) == size {
			m.whole = b
		}
		return m, err
	}
	if b, ok := r.cache.get(mapDir, name); ok {
		if m, err := parse(b); err == nil {
			return m, nil
		}
		r.cache.remove(mapDir, name)
	}
	want := size
	if size > mapWhole {
		want = mapFirstRead
	}
	b, err := r.be.Get(ctx, mapDir+"/"+name, 0, want)
	if err != nil {
		return nil, err
	}
	end, err := mapHead(b, size)
	if err != nil {
		return nil, err
	}
	if end > int64(len(b)) {
		rest, err := r.be.Get(ctx, mapDir+"/"+name, int64(len(b)), end-int64(len(b)))
		if err != nil {
			return nil, err
		}
		b = append(b, rest...)
	} else if want < size {
		b = b[:end]
	}
	m, err := parse(b)
	if err == nil {
		r.cache.put(mapDir, name, b)
	}
	return m, err
}

// mapBlock returns the contents of a block.
func (r *Repo) mapBlock(ctx context.Context, m *mapFile, i int) ([]byte, error) {
	b := m.blocks[i]
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data != nil {
		return b.data, nil
	}
	name := blockName(m.name, i)
	open := func(sealed []byte) error {
		p, err := r.keys.OpenMeta("map", name, sealed)
		if err != nil {
			return damage{err}
		}
		b.data = p
		return nil
	}
	if m.whole != nil {
		err := open(m.whole[b.off : b.off+b.size])
		return b.data, err
	}
	if sealed, ok := r.cache.get(mapDir, name); ok && open(sealed) == nil {
		return b.data, nil
	}
	sealed, err := r.be.Get(ctx, mapDir+"/"+m.name, b.off, b.size)
	if err != nil {
		return nil, err
	}
	if err := open(sealed); err != nil {
		return nil, err
	}
	r.cache.put(mapDir, name, sealed)
	return b.data, nil
}

// blockOf returns the number of the block that would list a blob, or -1.
func (m *mapFile) blockOf(kind crypto.Kind, id crypto.ID) int {
	found := -1
	for i, b := range m.blocks {
		if b.kind == byte(kind) && bytes.Compare(b.first[:], id[:16]) <= 0 {
			found = i // they are sorted, so the last one that starts early enough
		}
	}
	return found
}

// findInMap returns where a blob is, or nil if the map does not list it.
func (r *Repo) findInMap(ctx context.Context, m *mapFile, kind crypto.Kind, id crypto.ID) (*blobRef, error) {
	i := m.blockOf(kind, id)
	if i < 0 {
		return nil, nil
	}
	data, err := r.mapBlock(ctx, m, i)
	if err != nil {
		return nil, err
	}
	n, ok := sortSearch(len(data)/mapEntry, func(i int) int { return bytes.Compare(data[i*mapEntry:][:16], id[:16]) })
	if !ok {
		return nil, nil
	}
	e := data[n*mapEntry:][:mapEntry]
	no := int(binary.BigEndian.Uint32(e[16:]))
	b := packBlob{id: id, offset: binary.BigEndian.Uint32(e[20:]), length: binary.BigEndian.Uint32(e[24:]), raw: binary.BigEndian.Uint32(e[28:])}
	pb := no / mapPerBlock // the packs come first
	if pb >= len(m.blocks) || m.blocks[pb].kind != 'p' || no%mapPerBlock >= m.blocks[pb].count {
		return nil, damage{errors.New("the map is malformed")}
	}
	packs, err := r.mapBlock(ctx, m, pb)
	if err != nil {
		return nil, err
	}
	rec := packs[no%mapPerBlock*mapPack:][:mapPack]
	p := &packInfo{kind: kind, size: binary.BigEndian.Uint32(rec[32:]), blobs: []packBlob{b}, far: true}
	copy(p.id[:], rec)
	return &blobRef{p, 0}, nil
}

// sortSearch is a binary search among n sorted things.
func sortSearch(n int, compare func(i int) int) (int, bool) {
	lo, hi := 0, n
	for lo < hi {
		mid := (lo + hi) / 2
		if compare(mid) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo < n && compare(lo) == 0
}

// ---- looking around with maps ----

// farIndex finds blobs with maps instead of an index in memory.
type farIndex struct {
	r    *Repo
	maps []*mapFile

	mu   sync.Mutex
	seen map[crypto.ID][]byte // listings read before: every path starts at the top
	size int
}

func (f *farIndex) find(ctx context.Context, kind crypto.Kind, id crypto.ID) ([]blobRef, error) {
	var refs []blobRef
	for _, m := range f.maps {
		ref, err := f.r.findInMap(ctx, m, kind, id)
		if err != nil {
			return nil, err
		}
		if ref != nil {
			refs = append(refs, *ref)
		}
	}
	return refs, nil
}

// prepare reads the blocks that list some blobs, several at a time.
func (f *farIndex) prepare(ctx context.Context, kind crypto.Kind, ids []crypto.ID) error {
	type job struct {
		m *mapFile
		i int
	}
	want := map[job]bool{}
	for _, m := range f.maps {
		for _, id := range ids {
			if i := m.blockOf(kind, id); i >= 0 {
				want[job{m, i}] = true
			}
		}
	}
	jobs := slices.Collect(maps.Keys(want))
	return parallel(ctx, len(jobs), 8, func(ctx context.Context, i int) error {
		_, err := f.r.mapBlock(ctx, jobs[i].m, jobs[i].i)
		return err
	})
}

func (f *farIndex) remembered(id crypto.ID) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.seen[id]
	return b, ok
}

func (f *farIndex) remember(id crypto.ID, b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil || f.size+len(b) > mapSeen {
		f.seen, f.size = map[crypto.ID][]byte{}, 0
	}
	if _, ok := f.seen[id]; !ok {
		f.seen[id] = b
		f.size += len(b)
	}
}

// find returns every known location of a blob, best first.
func (r *Repo) find(ctx context.Context, idx *index, kind crypto.Kind, id crypto.ID) ([]blobRef, error) {
	if idx.far == nil {
		return idx.find(id), nil
	}
	return idx.far.find(ctx, kind, id)
}

// storedMaps lists the maps at the provider and opens them. It leaves out those of
// other versions, and returns the names of damaged ones.
func (r *Repo) storedMaps(ctx context.Context) (open []*mapFile, damaged []string, err error) {
	var infos []storage.Info
	if err := r.be.List(ctx, mapDir+"/", func(i storage.Info) error { infos = append(infos, i); return nil }); err != nil {
		return nil, nil, err
	}
	list := make([]*mapFile, len(infos))
	var mu sync.Mutex
	err = parallel(ctx, len(infos), 8, func(ctx context.Context, i int) error {
		name := strings.TrimPrefix(infos[i].Key, mapDir+"/")
		m, err := r.openMap(ctx, name, infos[i].Size)
		switch {
		case err == nil:
			list[i] = m
		case errors.Is(err, storage.ErrNotExist) || errors.Is(err, errOtherMap):
		case isDamage(err):
			mu.Lock()
			damaged = append(damaged, name)
			mu.Unlock()
		default:
			return err
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if !r.readOnly {
		for _, file := range r.cache.names(mapDir) {
			name, _, _ := strings.Cut(file, ".")
			if !slices.ContainsFunc(infos, func(i storage.Info) bool { return i.Key == mapDir+"/"+name }) {
				r.cache.remove(mapDir, file)
			}
		}
	}
	list = slices.DeleteFunc(list, func(m *mapFile) bool { return m == nil })
	slices.SortFunc(list, func(a, b *mapFile) int { return cmp.Or(b.blobs()-a.blobs(), strings.Compare(a.name, b.name)) })
	return list, damaged, nil
}

// useful leaves out maps that others make superfluous. The largest come first.
func useful(list []*mapFile) (keep, spare []*mapFile) {
	for _, m := range list {
		if slices.ContainsFunc(keep, func(k *mapFile) bool { return containsAll(k.covers, m.covers) }) {
			spare = append(spare, m)
		} else {
			keep = append(keep, m)
		}
	}
	return keep, spare
}

func containsAll(set, part []string) bool {
	in := make(map[string]bool, len(set))
	for _, s := range set {
		in[s] = true
	}
	return !slices.ContainsFunc(part, func(s string) bool { return !in[s] })
}

// lookAround returns an index that finds things with the maps, or nil if there
// are none.
func (r *Repo) lookAround(ctx context.Context, refresh bool) (*index, error) {
	r.farMu.Lock()
	defer r.farMu.Unlock()
	if r.far != nil && !refresh {
		return r.far, nil
	}
	list, _, err := r.storedMaps(ctx)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	keep, _ := useful(list)
	r.far = newIndex()
	r.far.far = &farIndex{r: r, maps: keep}
	return r.far, nil
}

// browse runs fn to look at a few folders or files. On a computer that has not
// read the index, it tries the maps first. fn runs again with the index if they
// do not have everything.
func (r *Repo) browse(ctx context.Context, fn func(idx *index) error) error {
	r.idxMu.Lock()
	loaded := r.idx != nil
	r.idxMu.Unlock()
	if !loaded && len(r.cache.names("index")) == 0 {
		for _, refresh := range []bool{false, true} {
			idx, err := r.lookAround(ctx, refresh)
			if idx == nil || err != nil {
				break
			}
			if err = fn(idx); err == nil || errors.Is(err, ErrNotFound) || ctx.Err() != nil {
				return err
			}
			if !isMissing(err) {
				break
			}
		}
	}
	return r.withIndex(ctx, fn)
}

// ---- keeping the maps up to date ----

// updateMaps makes maps of what the index objects list that no map covers yet.
// Small maps are merged into larger ones, so that there are never many, and the
// largest is only written again when the backup has grown a lot. A backup does not
// need maps, so failing here is no failure of anything else.
func (r *Repo) updateMaps(ctx context.Context) {
	if err := r.tryUpdateMaps(ctx); err != nil && ctx.Err() == nil {
		r.warn("the map for looking around quickly could not be updated; the backup is complete without it: %v", err)
	}
}

func (r *Repo) tryUpdateMaps(ctx context.Context) error {
	r.idxMu.Lock()
	idx, files := r.idx, maps.Clone(r.idxFiles)
	r.idxMu.Unlock()
	if idx == nil || r.readOnly {
		return nil
	}
	names := slices.Sorted(maps.Keys(files))
	r.farMu.Lock()
	done := containsAll(r.mapped, names)
	r.farMu.Unlock()
	if done {
		return nil
	}
	list, damaged, err := r.storedMaps(ctx)
	if err != nil {
		return err
	}
	// Another computer may have added index objects since this one read them, so
	// only what is really gone makes a map obsolete.
	now, err := r.listNames(ctx, "index")
	if err != nil {
		return err
	}
	var current []*mapFile
	old := damaged
	for _, m := range list {
		if containsAll(now, m.covers) {
			current = append(current, m)
		} else {
			old = append(old, m.name)
		}
	}
	current, spare := useful(current)
	for _, m := range spare {
		old = append(old, m.name)
	}
	covered := map[string]bool{}
	for _, m := range current {
		for _, c := range m.covers {
			covered[c] = true
		}
	}
	var add []string
	blobs := 0
	take := func(name string) {
		if !slices.Contains(add, name) {
			add = append(add, name)
			for _, id := range files[name] {
				if p := idx.pack(id); p != nil {
					blobs += len(p.blobs)
				}
			}
		}
	}
	for _, name := range names {
		if _, there := slices.BinarySearch(now, name); there && !covered[name] {
			take(name)
		}
	}
	if len(add) > 0 {
		for _, m := range slices.Backward(current) { // the smallest first
			if m.blobs() > max(2*blobs, mapSmall) {
				break
			}
			if !containsAll(names, m.covers) { // has something this computer has not read
				continue
			}
			for _, c := range m.covers {
				take(c)
			}
			old = append(old, m.name)
		}
		var packs []*packInfo
		listed := map[crypto.ID]bool{}
		for _, name := range add {
			for _, id := range files[name] {
				if p := idx.pack(id); p != nil && p.trashed >= 0 && !listed[id] {
					listed[id] = true
					packs = append(packs, p)
				}
			}
		}
		slices.Sort(add)
		slices.SortFunc(packs, func(a, b *packInfo) int { return bytes.Compare(a.id[:], b.id[:]) })
		name := crypto.RandomHex(16)
		b := encodeMap(r.keys, name, add, packs)
		if err := r.be.Put(ctx, mapDir+"/"+name, b); err != nil {
			return err
		}
	}
	// The new one is there, so the old ones can go. Where deleting is not
	// allowed they stay, and readers skip them.
	for _, name := range old {
		if err := r.be.Delete(ctx, mapDir+"/"+name); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			break
		}
	}
	r.farMu.Lock()
	r.mapped = names
	r.farMu.Unlock()
	return nil
}
