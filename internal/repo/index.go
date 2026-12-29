package repo

import (
	"slices"
	"sync"

	"stowaway/internal/crypto"
)

// index maps blobs to packs in memory, about 100 bytes per blob.
//
// A pack can be live, loose, or trashed. New backups only build on live packs.
// Reads accept all of them, so a snapshot stays readable even if a prune that
// ignored its lock condemned a pack it needs; the next prune recovers it.
type index struct {
	mu    sync.RWMutex
	packs map[crypto.ID]*packInfo
	refs  map[crypto.ID]blobRef   // one location of each blob
	more  map[crypto.ID][]blobRef // the others: two computers may store the same blob

	damaged []string // index and trash objects that could not be read

	far *farIndex // if set, this index is empty and the maps are asked
}

type blobRef struct {
	pack *packInfo
	i    uint32
}

func (r blobRef) blob() packBlob { return r.pack.blobs[r.i] }

// rank orders copies of a blob by how much they can be relied on.
func (r blobRef) rank() int {
	switch p := r.pack; {
	case p.live():
		return 0
	case p.trashed == 0:
		return 1 // loose
	case p.trashed > 0:
		return 2
	}
	return 3 // quarantined
}

func newIndex() *index {
	return &index{packs: map[crypto.ID]*packInfo{}, refs: map[crypto.ID]blobRef{}, more: map[crypto.ID][]blobRef{}}
}

// add registers a pack. A packInfo never changes once it is in an index; a new
// state means a new one. A pack listed both as live and as trashed is trashed:
// that happens when a prune was interrupted, or a pack was found damaged.
func (x *index) add(p *packInfo) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if old := x.packs[p.id]; old != nil {
		if old.trashed != 0 || p.trashed == 0 && (p.loose || !old.loose) {
			return
		}
		if len(p.blobs) == 0 {
			p.blobs, p.kind, p.bare = old.blobs, old.kind, len(old.blobs) > 0
		}
		for i, b := range old.blobs {
			x.remove(b.id, blobRef{old, uint32(i)})
		}
	}
	x.packs[p.id] = p
	for i, b := range p.blobs {
		ref := blobRef{p, uint32(i)}
		if _, ok := x.refs[b.id]; ok {
			x.more[b.id] = append(x.more[b.id], ref)
		} else {
			x.refs[b.id] = ref
		}
	}
}

func (x *index) remove(id crypto.ID, ref blobRef) {
	rest := x.more[id]
	if x.refs[id] != ref {
		rest = slices.DeleteFunc(rest, func(r blobRef) bool { return r == ref })
	} else if len(rest) > 0 {
		x.refs[id], rest = rest[0], rest[1:]
	} else {
		delete(x.refs, id)
	}
	if len(rest) == 0 {
		delete(x.more, id)
	} else {
		x.more[id] = rest
	}
}

func (x *index) pack(id crypto.ID) *packInfo {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.packs[id]
}

func (x *index) isLive(id crypto.ID) bool {
	r, ok := x.refs[id]
	return ok && (r.pack.live() || slices.ContainsFunc(x.more[id], func(r blobRef) bool { return r.pack.live() }))
}

func (x *index) hasLive(id crypto.ID) bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.isLive(id)
}

// stored is how many bytes one copy of a blob takes, or 0 if it is lost.
func (x *index) stored(id crypto.ID) int64 {
	x.mu.RLock()
	defer x.mu.RUnlock()
	if r, ok := x.refs[id]; ok {
		return int64(r.blob().length)
	}
	return 0
}

// find returns every known location of a blob, best first.
func (x *index) find(id crypto.ID) []blobRef {
	x.mu.RLock()
	defer x.mu.RUnlock()
	r, ok := x.refs[id]
	if !ok {
		return nil
	}
	more := x.more[id]
	refs := append(make([]blobRef, 0, 1+len(more)), r)
	if len(more) > 0 {
		refs = append(refs, more...)
		slices.SortStableFunc(refs, func(a, b blobRef) int { return a.rank() - b.rank() })
	}
	return refs
}

// count returns the number of live blobs and their size before compression.
func (x *index) count() (blobs int, raw int64) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	for id, r := range x.refs {
		if x.isLive(id) {
			blobs++
			raw += int64(r.blob().raw)
		}
	}
	return blobs, raw
}

func (x *index) all() []*packInfo {
	x.mu.RLock()
	defer x.mu.RUnlock()
	out := make([]*packInfo, 0, len(x.packs))
	for _, p := range x.packs {
		out = append(out, p)
	}
	return out
}
