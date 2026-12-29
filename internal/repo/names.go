package repo

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// To search a backup by name, a device needs every name in it but nothing else.
// So the newest backup of each computer also keeps its names in parts:
//
//	names/m1-<random>   sealed JSON of a nameList: which folders it is about, and its parts
//	names/p1-<half ID>  sealed: uint32 length, and some thousand names, compressed like a blob
//
// A part is cut where the names themselves say so, and is called after what is in
// it. A backup in which few names changed therefore only writes a few parts, and a
// device that has the others does not read them again. Like maps, names are made
// from the listings, and those decide: a list is only used if it was made from
// exactly the folders that are searched.
//
// A part is a run of records: 0, a folder, and then the things in it, each as
// its type and its name. Strings have their length in front, as a uvarint.
const (
	nameDir      = "names"
	nameListPre  = "m1-"
	namePartPre  = "p1-"
	kindNames    = crypto.Kind('n')
	partMin      = 2048 // names
	partMax      = 32768
	partMask     = 8191 // on average that many more
	partMaxBytes = 64 << 20
)

const (
	recDir = iota
	recFile
	recFolder
	recLink
	recOther
)

type nameList struct {
	Host     string    `json:"host"`
	Snapshot string    `json:"snapshot"`
	Time     time.Time `json:"time"`
	Tree     crypto.ID `json:"tree"`
	Parts    []string  `json:"parts"`
}

// dirNames is what a search needs of one listing.
type dirNames struct {
	recs []byte      // type, length, name
	subs []crypto.ID // of the folders among them, in order
}

func namesOf(nodes []*node) *dirNames {
	d := &dirNames{}
	n := 0
	for _, x := range nodes {
		n += len(x.name()) + 2
	}
	d.recs = make([]byte, 0, n)
	for _, x := range nodes {
		typ := byte(recOther)
		switch x.Type {
		case TypeFile:
			typ = recFile
		case TypeDir:
			typ = recFolder
			d.subs = append(d.subs, x.Subtree)
		case TypeSymlink:
			typ = recLink
		}
		d.recs = appendRec(d.recs, typ, x.name())
	}
	return d
}

func appendRec(b []byte, typ byte, s string) []byte {
	b = append(b, typ)
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func encodePart(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), encodeBlob(b)...)
}

func decodePart(b []byte) ([]byte, error) {
	if len(b) < 4 || binary.BigEndian.Uint32(b) > partMaxBytes {
		return nil, damage{errors.New("the list of names is malformed")}
	}
	out, err := decodeBlob(b[4:], binary.BigEndian.Uint32(b))
	if err != nil {
		return nil, damage{err}
	}
	return out, nil
}

// eachRec calls fn for the records of a part. The name is only valid during the call.
func eachRec(b []byte, fn func(typ byte, name []byte)) error {
	for len(b) > 0 {
		n, w := binary.Uvarint(b[1:])
		if w <= 0 || n > uint64(len(b)-1-w) || b[0] > recOther {
			return damage{errors.New("the list of names is malformed")}
		}
		end := 1 + w + int(n)
		fn(b[0], b[1+w:end])
		b = b[end:]
	}
	return nil
}

// walkNames goes through all folders from the top and calls fn for everything in
// them. get returns the names in a folder.
func walkNames(ctx context.Context, root crypto.ID, get func(crypto.ID) (*dirNames, error), fn func(dir string, typ byte, name []byte)) error {
	var walk func(id crypto.ID, dir string) error
	walk = func(id crypto.ID, dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := get(id)
		if err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		var below []string
		if err := eachRec(d.recs, func(typ byte, name []byte) {
			fn(dir, typ, name)
			if typ == recFolder {
				below = append(below, string(name))
			}
		}); err != nil {
			return err
		}
		for i, name := range below {
			if err := walk(d.subs[i], path.Join(dir, name)); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, "/")
}

// partCutter gathers names into parts.
type partCutter struct {
	buf   []byte
	count int
	dir   string
	seed  uint64
	open  bool // the current folder is in buf
	emit  func(part []byte) error
	err   error
}

func (c *partCutter) add(dir string, typ byte, name []byte) {
	if dir != c.dir || c.seed == 0 {
		h := fnv.New64a()
		h.Write([]byte(dir))
		c.dir, c.seed, c.open = dir, h.Sum64()|1, false
	}
	if c.count >= partMin {
		h := c.seed
		for _, b := range name {
			h = (h ^ uint64(b)) * 1099511628211
		}
		if (h^h>>32)&partMask == 0 || c.count >= partMax {
			c.flush()
		}
	}
	if !c.open {
		c.buf, c.open = appendRec(c.buf, recDir, dir), true
	}
	c.buf = appendRec(c.buf, typ, string(name))
	c.count++
}

func (c *partCutter) flush() {
	if c.count > 0 && c.err == nil {
		c.err = c.emit(c.buf)
	}
	c.buf, c.count, c.open = nil, 0, false
}

// ---- keeping them up to date ----

// updateNames stores the names of a new snapshot. listings has those of the folders
// that this backup looked at. A backup does not need them, so failing here is no
// failure of anything else.
func (r *Repo) updateNames(ctx context.Context, idx *index, snap *Snapshot, listings map[crypto.ID]*dirNames) {
	if err := r.tryUpdateNames(ctx, idx, snap, listings); err != nil && ctx.Err() == nil {
		r.warn("the list of names for searching could not be updated; the backup is complete without it: %v", err)
	}
}

func (r *Repo) tryUpdateNames(ctx context.Context, idx *index, snap *Snapshot, listings map[crypto.ID]*dirNames) error {
	lists, parts, bad, err := r.storedNames(ctx)
	if err != nil {
		return err
	}
	for _, l := range lists {
		if l.Host == snap.Host && l.Tree == snap.Tree && containsAll(parts, l.Parts) {
			return nil
		}
	}
	list := &nameList{Host: snap.Host, Snapshot: snap.ID, Time: snap.Time, Tree: snap.Tree, Parts: []string{}}
	have := map[string]bool{}
	for _, p := range parts {
		have[p] = true
	}
	cut := &partCutter{emit: func(b []byte) error {
		id := r.keys.BlobID(kindNames, b)
		name := namePartPre + id.String()[:32]
		list.Parts = append(list.Parts, name)
		if have[name] {
			return nil
		}
		have[name] = true
		sealed := r.keys.SealMeta("names", name, encodePart(b))
		if err := r.be.Put(ctx, nameDir+"/"+name, sealed); err != nil {
			return err
		}
		r.cache.put(nameDir, name, sealed)
		return nil
	}}
	err = walkNames(ctx, snap.Tree, func(id crypto.ID) (*dirNames, error) {
		if cut.err != nil {
			return nil, cut.err
		}
		if d := listings[id]; d != nil {
			return d, nil
		}
		t, err := r.loadTree(ctx, idx, id) // kept from an earlier backup, as it could not be read
		if err != nil {
			return nil, err
		}
		return namesOf(t.Nodes), nil
	}, cut.add)
	cut.flush()
	if err := errors.Join(err, cut.err); err != nil {
		return err
	}
	js, err := json.Marshal(list)
	if err != nil {
		return err
	}
	name := nameListPre + crypto.RandomHex(16)
	sealed := r.keys.SealMeta("names", name, js)
	if err := r.be.Put(ctx, nameDir+"/"+name, sealed); err != nil {
		return err
	}
	r.cache.put(nameDir, name, sealed)
	for old, l := range lists {
		if l.Host == snap.Host {
			bad = append(bad, old)
			delete(lists, old)
		}
	}
	lists[name] = list
	return r.dropNames(ctx, lists, slices.Collect(maps.Keys(have)), bad)
}

// tidyNames removes lists that no snapshot fits any more: that of a computer whose
// backups are gone, or one from before files were taken out of the backups.
func (r *Repo) tidyNames(ctx context.Context, snaps []Snapshot) {
	lists, parts, bad, err := r.storedNames(ctx)
	if err == nil {
		for name, l := range lists {
			if !slices.ContainsFunc(snaps, func(s Snapshot) bool { return s.Tree == l.Tree }) {
				bad = append(bad, name)
				delete(lists, name)
			}
		}
		err = r.dropNames(ctx, lists, parts, bad)
	}
	if err != nil && ctx.Err() == nil {
		r.warn("old lists of names could not be removed: %v", err)
	}
}

// dropNames deletes some lists, and then the parts that no list needs. If another
// computer was just about to use one, its next backup stores it again. Until then
// it is searched without the list.
func (r *Repo) dropNames(ctx context.Context, lists map[string]*nameList, parts, gone []string) error {
	for _, l := range lists {
		parts = slices.DeleteFunc(parts, func(p string) bool { return slices.Contains(l.Parts, p) })
	}
	for _, name := range append(gone, parts...) {
		if err := r.be.Delete(ctx, nameDir+"/"+name); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil // where deleting is not allowed they stay
		}
		r.cache.remove(nameDir, name)
	}
	return nil
}

// storedNames returns the lists at the provider, the names of the parts there, and
// those of damaged lists. Objects of other versions are left alone.
func (r *Repo) storedNames(ctx context.Context) (lists map[string]*nameList, parts, bad []string, err error) {
	all, err := r.listNames(ctx, nameDir)
	if err != nil {
		return nil, nil, nil, err
	}
	var names []string
	for _, n := range all {
		if strings.HasPrefix(n, nameListPre) {
			names = append(names, n)
		} else if strings.HasPrefix(n, namePartPre) {
			parts = append(parts, n)
		}
	}
	lists = map[string]*nameList{}
	var mu sync.Mutex
	err = parallel(ctx, len(names), 8, func(ctx context.Context, i int) error {
		l := new(nameList)
		js, err := r.loadMeta(ctx, "names", nameDir, names[i])
		if errors.Is(err, storage.ErrNotExist) {
			return nil
		}
		if err == nil && json.Unmarshal(js, l) != nil {
			err = damage{errors.New("the list of names is malformed")}
		}
		mu.Lock()
		defer mu.Unlock()
		if isDamage(err) {
			bad = append(bad, names[i])
			return nil
		} else if err != nil {
			return err
		}
		lists[names[i]] = l
		return nil
	})
	if err == nil && !r.readOnly {
		r.cache.keep(nameDir, all)
	}
	return lists, parts, bad, err
}

// ---- searching ----

// nameIndex holds every name of a snapshot in one piece of memory, so that
// looking through a million of them takes some milliseconds.
type nameIndex struct {
	tree   crypto.ID
	names  []byte   // each with a "/" in front, which no name contains
	folded []byte   // the same in lower case, with every name in the same place
	starts []uint32 // where each name starts, after its "/"
	dirs   []string // the folders, in the order of their contents
	firsts []uint32 // the number of the first name in each
}

func (x *nameIndex) add(dir string, _ byte, name []byte) {
	if n := len(x.dirs); n == 0 || x.dirs[n-1] != dir {
		x.dirs = append(x.dirs, dir)
		x.firsts = append(x.firsts, uint32(len(x.starts)))
	}
	x.names = append(append(x.names, '/'), name...)
	x.folded = appendLower(append(x.folded, '/'), name)
	x.starts = append(x.starts, uint32(len(x.names)-len(name)))
}

// appendLower appends s in lower case. The few letters whose lower case takes
// another number of bytes stay as they are, so that every name keeps its place.
func appendLower(b, s []byte) []byte {
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			b = append(b, c)
			i++
			continue
		}
		r, n := utf8.DecodeRune(s[i:])
		if l := unicode.ToLower(r); r != utf8.RuneError && utf8.RuneLen(l) == n {
			b = utf8.AppendRune(b, l)
		} else {
			b = append(b, s[i:i+n]...)
		}
		i += n
	}
	return b
}

func (x *nameIndex) bounds(i int) (from, to int) {
	from, to = int(x.starts[i]), len(x.names)
	if i+1 < len(x.starts) {
		to = int(x.starts[i+1]) - 1
	}
	return from, to
}

func (x *nameIndex) dirOf(i int) string {
	n, ok := slices.BinarySearch(x.firsts, uint32(i))
	if !ok {
		n--
	}
	return x.dirs[n]
}

type hit struct{ dir, name string }

// search returns the best matches: names that are the query, then those that
// start with it, then those with a word that does, then the others.
func (x *nameIndex) search(query string, limit int) ([]hit, error) {
	q := appendLower(nil, []byte(strings.TrimSpace(query)))
	if len(q) == 0 {
		return nil, errors.New("the search is empty")
	}
	if bytes.IndexByte(q, '/') >= 0 {
		return nil, nil // no name has one
	}
	wild := bytes.ContainsAny(q, "*?")
	need := q // what every match contains
	if wild {
		if _, err := path.Match(string(q), ""); err != nil {
			return nil, fmt.Errorf("search pattern %q: %w", query, err)
		}
		need = nil
		if !bytes.ContainsAny(q, `[\`) {
			for _, part := range bytes.FieldsFunc(q, func(r rune) bool { return r == '*' || r == '?' }) {
				if len(part) > len(need) {
					need = part
				}
			}
		}
	}
	var ranks [4][]int
	take := func(i, at int) {
		from, to := x.bounds(i)
		name := x.folded[from:to]
		rank := 3
		switch {
		case wild:
			if ok, _ := path.Match(string(q), string(name)); !ok {
				return
			}
		case at > 0: // in the middle; a better place may follow
			for ; at >= 0; at = nextAt(name, q, at+1) {
				if r, _ := utf8.DecodeLastRune(name[:at]); !unicode.IsLetter(r) && !unicode.IsDigit(r) {
					rank = 2
					break
				}
			}
		case len(name) == len(q) || bytes.LastIndexByte(name, '.') == len(q):
			rank = 0
		default:
			rank = 1
		}
		if len(ranks[rank]) < limit {
			ranks[rank] = append(ranks[rank], i)
		}
	}
	if len(need) == 0 {
		for i := range x.starts {
			take(i, 0)
		}
	} else {
		for i, pos := 0, 0; ; i++ {
			n := bytes.Index(x.folded[pos:], need)
			if n < 0 {
				break
			}
			pos += n
			// Names are short, so the next match is often close by.
			next, _ := slices.BinarySearch(x.starts[i:], uint32(pos)+1)
			i += next - 1
			take(i, pos-int(x.starts[i]))
			if i+1 == len(x.starts) {
				break
			}
			pos = int(x.starts[i+1])
		}
	}
	var out []hit
	for _, list := range ranks {
		for _, i := range list {
			if len(out) == limit {
				return out, nil
			}
			from, to := x.bounds(i)
			out = append(out, hit{x.dirOf(i), string(x.names[from:to])})
		}
	}
	return out, nil
}

func nextAt(s, sub []byte, from int) int {
	if n := bytes.Index(s[from:], sub); n >= 0 {
		return from + n
	}
	return -1
}

// nameLoad is a nameIndex that is being read, or was.
type nameLoad struct {
	tree crypto.ID
	done chan struct{}
	x    *nameIndex
	err  error
}

const keepNameIndexes = 2

// namesIn returns the names in a snapshot. Reading them goes on when the caller
// gives up, because the next one, a letter later, wants the same.
func (r *Repo) namesIn(ctx context.Context, s *Snapshot) (*nameIndex, error) {
	r.namesMu.Lock()
	i := slices.IndexFunc(r.names, func(l *nameLoad) bool { return l.tree == s.Tree })
	var l *nameLoad
	if i >= 0 {
		l = r.names[i]
		r.names = append(slices.Delete(r.names, i, i+1), l) // the last one was used last
	} else {
		l = &nameLoad{tree: s.Tree, done: make(chan struct{})}
		r.names = append(r.names, l)
		if len(r.names) > keepNameIndexes {
			r.names = slices.Delete(r.names, 0, 1)
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
			defer cancel()
			l.x, l.err = r.readNames(ctx, s)
			if l.err != nil {
				r.namesMu.Lock()
				r.names = slices.DeleteFunc(r.names, func(o *nameLoad) bool { return o == l })
				r.namesMu.Unlock()
			}
			close(l.done)
		}()
	}
	r.namesMu.Unlock()
	select {
	case <-l.done:
		return l.x, l.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *Repo) readNames(ctx context.Context, s *Snapshot) (*nameIndex, error) {
	if x, err := r.readNameList(ctx, s); x != nil && err == nil {
		return x, nil
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// An older snapshot, or something is wrong with the list: read all folders.
	var x *nameIndex
	err := r.withIndex(ctx, func(idx *index) error {
		x = &nameIndex{tree: s.Tree}
		return walkNames(ctx, s.Tree, func(id crypto.ID) (*dirNames, error) {
			t, err := r.loadTree(ctx, idx, id)
			if err != nil {
				return nil, err
			}
			return namesOf(t.Nodes), nil
		}, x.add)
	})
	if err != nil {
		return nil, err
	}
	return x, nil
}

// readNameList returns nil if there is no list for exactly this snapshot.
func (r *Repo) readNameList(ctx context.Context, s *Snapshot) (*nameIndex, error) {
	lists, _, _, err := r.storedNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, l := range lists {
		if l.Tree != s.Tree {
			continue
		}
		parts := make([][]byte, len(l.Parts))
		err := parallel(ctx, len(parts), 8, func(ctx context.Context, i int) error {
			b, err := r.loadMeta(ctx, "names", nameDir, l.Parts[i])
			if err != nil {
				return err
			}
			parts[i], err = decodePart(b)
			return err
		})
		if err != nil {
			return nil, err
		}
		x := &nameIndex{tree: s.Tree}
		for i, p := range parts {
			dir := ""
			if err := eachRec(p, func(typ byte, name []byte) {
				if typ == recDir {
					dir = string(name)
				} else {
					x.add(dir, typ, name)
				}
			}); err != nil {
				return nil, err
			}
			parts[i] = nil
		}
		return x, nil
	}
	return nil, nil
}

// Search finds entries whose name contains query (case-insensitive), or matches
// it if it contains * or ?. The best matches come first. limit <= 0 means 1000.
func (r *Repo) Search(ctx context.Context, snapshotID, query string, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 1000
	}
	// Every letter typed is a search, so do not ask the provider which snapshots
	// there are if this one is known.
	r.snapMu.Lock()
	s := r.snaps[snapshotID]
	r.snapMu.Unlock()
	if s == nil {
		var err error
		if s, err = r.Snapshot(ctx, snapshotID); err != nil {
			return nil, err
		}
	}
	if _, err := (&nameIndex{}).search(query, limit); err != nil {
		return nil, err
	}
	x, err := r.namesIn(ctx, s)
	if err != nil {
		return nil, err
	}
	hits, err := x.search(query, limit)
	if err != nil {
		return nil, err
	}
	var out []Entry
	err = r.browse(ctx, func(idx *index) (err error) {
		out, err = r.describe(ctx, idx, s, hits)
		return err
	})
	return out, err
}

// describe adds sizes and dates, which are in the listings. It reads those that it
// needs from the top down, and all of one level at the same time.
func (r *Repo) describe(ctx context.Context, idx *index, s *Snapshot, hits []hit) ([]Entry, error) {
	levels := map[int]map[string]bool{0: {"/": true}}
	deepest := 0
	for _, h := range hits {
		for dir := h.dir; dir != "/"; dir = path.Dir(dir) {
			depth := strings.Count(dir, "/")
			deepest = max(deepest, depth)
			if levels[depth] == nil {
				levels[depth] = map[string]bool{}
			}
			if levels[depth][dir] {
				break
			}
			levels[depth][dir] = true
		}
	}
	trees := map[string]*tree{}
	if len(hits) == 0 {
		return []Entry{}, nil
	}
	for depth := 0; depth <= deepest; depth++ {
		dirs := slices.Collect(maps.Keys(levels[depth]))
		read := make([]*tree, len(dirs))
		err := parallel(ctx, len(dirs), 24, func(ctx context.Context, i int) error {
			id := s.Tree
			if dirs[i] != "/" {
				up, name := path.Split(dirs[i])
				n := trees[path.Clean(up)].find(name)
				if n == nil || n.Type != TypeDir {
					return fmt.Errorf("%s: %w", dirs[i], ErrNotFound)
				}
				id = n.Subtree
			}
			t, err := r.loadTree(ctx, idx, id)
			read[i] = t
			return err
		})
		if err != nil {
			return nil, err
		}
		for i, dir := range dirs {
			trees[dir] = read[i]
		}
	}
	out := make([]Entry, 0, len(hits))
	for _, h := range hits {
		if n := trees[h.dir].find(h.name); n != nil {
			out = append(out, n.entry(h.dir))
		}
	}
	return out, nil
}
