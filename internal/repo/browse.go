package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"

	"stowaway/internal/crypto"
)

// at runs fn with the node at a path in a snapshot, using with to find things:
// browse for one folder or file, withIndex for many. fn may run several times.
func (r *Repo) at(ctx context.Context, with func(context.Context, func(*index) error) error, snapshotID, p string, fn func(idx *index, s *Snapshot, n *node) error) error {
	s, err := r.Snapshot(ctx, snapshotID)
	if err != nil {
		return err
	}
	return with(ctx, func(idx *index) error {
		n, err := r.lookupIn(ctx, idx, s, p)
		if err != nil {
			return err
		}
		return fn(idx, s, n)
	})
}

// List returns the children of a directory in a snapshot, directories first.
func (r *Repo) List(ctx context.Context, snapshotID, p string) ([]Entry, error) {
	p = path.Clean("/" + p)
	var t *tree
	var single *node
	err := r.at(ctx, r.browse, snapshotID, p, func(idx *index, _ *Snapshot, n *node) (err error) {
		single = nil
		if n.Type != TypeDir {
			single = n
			return nil
		}
		t, err = r.loadTree(ctx, idx, n.Subtree)
		return err
	})
	if err != nil {
		return nil, err
	}
	if single != nil {
		return []Entry{single.entry(path.Dir(p))}, nil
	}
	out := make([]Entry, len(t.Nodes))
	for i, c := range t.Nodes {
		out[i] = c.entry(p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if di, dj := out[i].Type == TypeDir, out[j].Type == TypeDir; di != dj {
			return di
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// Search finds entries whose name contains query (case-insensitive), or matches
// it if it contains * or ?. limit <= 0 means 1000.
func (r *Repo) Search(ctx context.Context, snapshotID, query string, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 1000
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil, errors.New("the search is empty")
	}
	match := func(name string) bool { return strings.Contains(name, q) }
	if strings.ContainsAny(q, "*?") {
		if _, err := path.Match(q, ""); err != nil {
			return nil, fmt.Errorf("search pattern %q: %w", query, err)
		}
		match = func(name string) bool { ok, _ := path.Match(q, name); return ok }
	}
	var out []Entry
	err := r.at(ctx, r.withIndex, snapshotID, "/", func(idx *index, s *Snapshot, _ *node) error {
		out = []Entry{}
		return r.walkTree(ctx, idx, s.Tree, "/", func(dir string, n *node) (bool, error) {
			if match(strings.ToLower(n.name())) {
				out = append(out, n.entry(dir))
				if len(out) >= limit {
					return false, errStopWalk
				}
			}
			return true, nil
		})
	})
	if errors.Is(err, errStopWalk) {
		err = nil
	}
	return out, err
}

// Versions lists the distinct versions of one path, newest first.
func (r *Repo) Versions(ctx context.Context, p string) ([]FileVersion, error) {
	snaps, err := r.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	p = path.Clean("/" + p)
	var out []FileVersion
	last := map[string]*node{} // per host: two computers can have the same path
	lastAt := map[string]int{}
	for i := len(snaps) - 1; i >= 0; i-- { // oldest first
		s := &snaps[i]
		var n *node
		err := r.withIndex(ctx, func(idx *index) (err error) {
			n, err = r.lookupIn(ctx, idx, s, p)
			return err
		})
		if errors.Is(err, ErrNotFound) {
			delete(last, s.Host)
			continue
		} else if err != nil {
			return nil, err
		}
		if o := last[s.Host]; o != nil && o.Type == n.Type && o.Size == n.Size && slices.Equal(o.Content, n.Content) &&
			(n.Type != TypeDir || o.Subtree == n.Subtree) && o.target() == n.target() {
			out[lastAt[s.Host]].LastSeen = s.Time
			continue
		}
		last[s.Host], lastAt[s.Host] = n, len(out)
		out = append(out, FileVersion{SnapshotID: s.ID, Time: s.Time, LastSeen: s.Time, Entry: n.entry(path.Dir(p))})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: %w", p, ErrNotFound)
	}
	slices.Reverse(out)
	return out, nil
}

// OpenFile streams one file from a snapshot.
func (r *Repo) OpenFile(ctx context.Context, snapshotID, p string) (io.ReadSeekCloser, Entry, error) {
	f := &fileReader{ctx: ctx, r: r, cur: -1}
	var e Entry
	err := r.at(ctx, r.browse, snapshotID, p, func(idx *index, _ *Snapshot, n *node) (err error) {
		e = n.entry(path.Dir(path.Clean("/" + p)))
		if n.Type != TypeFile {
			return fmt.Errorf("%s is not a file", p)
		}
		f.idx, f.n = idx, n
		if f.offsets, err = r.offsets(ctx, idx, n); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		return nil
	})
	if err != nil {
		return nil, e, err
	}
	return f, e, nil
}

// offsets returns where each chunk of a file starts, plus the total size.
func (r *Repo) offsets(ctx context.Context, idx *index, n *node) ([]int64, error) {
	off := make([]int64, len(n.Content)+1)
	if idx.far != nil {
		if err := idx.far.prepare(ctx, crypto.Data, n.Content); err != nil {
			return nil, err
		}
	}
	for i, id := range n.Content {
		refs, err := r.find(ctx, idx, crypto.Data, id)
		if err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			return nil, fmt.Errorf("part %d of %d is %w", i+1, len(n.Content), errNotIndexed)
		}
		off[i+1] = off[i] + int64(refs[0].blob().raw)
	}
	if off[len(n.Content)] != n.Size {
		return nil, fmt.Errorf("its parts add up to %d bytes instead of %d", off[len(n.Content)], n.Size)
	}
	return off, nil
}

type fileReader struct {
	ctx     context.Context
	r       *Repo
	idx     *index
	n       *node
	offsets []int64
	pos     int64
	cur     int // index of the chunk in buf, or -1
	buf     []byte
}

func (f *fileReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if f.pos >= f.n.Size {
		return 0, io.EOF
	}
	i := sort.Search(len(f.n.Content), func(i int) bool { return f.offsets[i+1] > f.pos })
	if i != f.cur {
		b, err := f.r.loadBlob(f.ctx, f.idx, crypto.Data, f.n.Content[i])
		if err != nil && isMissing(err) { // pruned by another computer since we looked?
			if fresh, ierr := f.r.loadIndex(f.ctx, true); ierr == nil {
				f.idx = fresh
				b, err = f.r.loadBlob(f.ctx, f.idx, crypto.Data, f.n.Content[i])
			}
		}
		if err != nil {
			return 0, err
		}
		f.cur, f.buf = i, b
	}
	n := copy(p, f.buf[f.pos-f.offsets[i]:])
	f.pos += int64(n)
	return n, nil
}

func (f *fileReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += f.pos
	case io.SeekEnd:
		off += f.n.Size
	}
	if off < 0 {
		return 0, errors.New("seek before the start of the file")
	}
	f.pos = off
	return off, nil
}

func (f *fileReader) Close() error { f.buf = nil; f.cur = -1; return nil }

// Diff lists what changed from one snapshot to another. Directories that are
// identical are not read, so comparing neighbours is fast.
func (r *Repo) Diff(ctx context.Context, oldID, newID string) ([]DiffEntry, error) {
	a, err := r.Snapshot(ctx, oldID)
	if err != nil {
		return nil, err
	}
	b, err := r.Snapshot(ctx, newID)
	if err != nil {
		return nil, err
	}
	var out []DiffEntry
	err = r.withIndex(ctx, func(idx *index) (err error) {
		out, err = r.diff(ctx, idx, a.Tree, b.Tree)
		return err
	})
	return out, err
}

func (r *Repo) diff(ctx context.Context, idx *index, a, b crypto.ID) ([]DiffEntry, error) {
	out := []DiffEntry{}
	whole := func(dir string, n *node, change string) error {
		out = append(out, DiffEntry{path.Join(dir, n.name()), change, n.Type, n.Size})
		if n.Type != TypeDir {
			return nil
		}
		return r.walkTree(ctx, idx, n.Subtree, path.Join(dir, n.name()), func(d string, c *node) (bool, error) {
			out = append(out, DiffEntry{path.Join(d, c.name()), change, c.Type, c.Size})
			return true, nil
		})
	}
	var cmp func(dir string, x, y crypto.ID) error
	cmp = func(dir string, x, y crypto.ID) error {
		if x == y {
			return nil
		}
		tx, err := r.loadTree(ctx, idx, x)
		if err != nil {
			return err
		}
		ty, err := r.loadTree(ctx, idx, y)
		if err != nil {
			return err
		}
		for i, j := 0, 0; i < len(tx.Nodes) || j < len(ty.Nodes); {
			switch {
			case j == len(ty.Nodes) || i < len(tx.Nodes) && tx.Nodes[i].name() < ty.Nodes[j].name():
				if err := whole(dir, tx.Nodes[i], "removed"); err != nil {
					return err
				}
				i++
			case i == len(tx.Nodes) || tx.Nodes[i].name() > ty.Nodes[j].name():
				if err := whole(dir, ty.Nodes[j], "added"); err != nil {
					return err
				}
				j++
			default:
				o, n := tx.Nodes[i], ty.Nodes[j]
				i, j = i+1, j+1
				p := path.Join(dir, n.name())
				switch {
				case o.Type != n.Type:
					if err := errors.Join(whole(dir, o, "removed"), whole(dir, n, "added")); err != nil {
						return err
					}
				case n.Type == TypeDir:
					if err := cmp(p, o.Subtree, n.Subtree); err != nil {
						return err
					}
				case !slices.Equal(o.Content, n.Content) || o.target() != n.target():
					out = append(out, DiffEntry{p, "modified", n.Type, n.Size})
				case o.MTime != n.MTime || o.Mode != n.Mode || o.Attrs != n.Attrs || o.UID != n.UID || o.GID != n.GID:
					out = append(out, DiffEntry{p, "metadata", n.Type, n.Size})
				}
			}
		}
		return nil
	}
	err := cmp("/", a, b)
	return out, err
}

// Stats describes what the repository occupies at the provider.
func (r *Repo) Stats(ctx context.Context) (*Stats, error) {
	snaps, err := r.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	st := &Stats{Snapshots: len(snaps)}
	for _, s := range snaps {
		st.LogicalBytes += s.Stats.Bytes
	}
	for _, p := range idx.all() {
		if !p.live() {
			st.TrashBytes += int64(p.size)
			continue
		}
		st.Packs++
		st.StoredBytes += int64(p.size)
	}
	st.Blobs, st.UniqueBytes = idx.count()
	return st, nil
}
