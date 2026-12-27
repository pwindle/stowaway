package repo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"stowaway/internal/crypto"
)

// ---- leaving something out of old backups too ----

// StripOptions says what to take out of the snapshots of one computer.
type StripOptions struct {
	Excludes []string // exactly these; the default ones are not added
	Host     string   // empty: this computer
	DryRun   bool
	Progress func(Progress)
}

// StripResult is what Strip did, or would do.
type StripResult struct {
	Snapshots int   `json:"snapshots"` // that held something of it
	Files     int64 `json:"files"`     // the most that one of them held
	Bytes     int64 `json:"bytes"`     // stored for nothing else, so Prune will free it
	// Skipped snapshots stay as they are, because parts of them are damaged.
	Skipped int `json:"skipped"`
}

// Strip replaces the snapshots of a computer by ones without the files that
// match the patterns. The folders to back up themselves stay, even if they match.
//
// Like any snapshot that was removed, the old ones can be brought back with
// RestoreRemoved until Prune deletes their data.
func (r *Repo) Strip(ctx context.Context, o StripOptions) (*StripResult, error) {
	if len(o.Excludes) == 0 {
		return nil, errors.New("nothing was chosen to be removed from the old backups")
	}
	ex, err := newExcluder(BackupOptions{NoDefaultExcludes: true, Excludes: o.Excludes})
	if err != nil {
		return nil, err
	}
	ex.marks = false // the folders of today say nothing about old backups
	if o.Host == "" {
		o.Host, _ = os.Hostname()
	}
	var held *heldLock
	if !o.DryRun {
		if ctx, held, err = r.lock(ctx, lockShared); err != nil {
			return nil, err
		}
		defer held.release()
	}
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		return nil, err
	}
	all, err := r.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	saver := r.newSaver(ctx, idx, 0, o.DryRun, false)
	st := &stripper{r: r, ctx: saver.ctx, idx: idx, s: saver, ex: ex, memo: map[stripKey]stripped{},
		dropped: map[crypto.ID]stripped{}, kept: map[crypto.ID]struct{}{}, gone: map[crypto.ID]struct{}{}}
	res := &StripResult{}
	var others []Snapshot
	var old, made []*Snapshot
	run := func() error {
		for i := range all {
			s := &all[i]
			if s.Host != o.Host {
				others = append(others, *s)
				continue
			}
			if o.Progress != nil {
				o.Progress(Progress{Phase: "scanning", FilesDone: int64(i), FilesTotal: int64(len(all)), Current: clockTime(s.Time)})
			}
			n, err := st.snapshot(s)
			if st.ctx.Err() != nil {
				return context.Cause(st.ctx)
			} else if err != nil {
				r.warn("the backup of %s cannot be changed: %v", clockTime(s.Time), err)
				res.Skipped++
				others = append(others, *s) // what it needs stays
				continue
			}
			if n == nil {
				continue
			}
			if n.Stats.Files <= 0 && s.Stats.Files > 0 {
				return fmt.Errorf("nothing would be left of the backup of %s", clockTime(s.Time))
			}
			res.Snapshots++
			res.Files = max(res.Files, s.Stats.Files-n.Stats.Files)
			old, made = append(old, s), append(made, n)
		}
		return nil
	}
	err = run()
	if err != nil {
		saver.cancel(err)
	}
	if ferr := saver.finish(); err == nil {
		err = ferr
	}
	if err != nil {
		return nil, err
	}
	need, _, err := r.used(ctx, idx, others, true, nil)
	if err != nil {
		return nil, err
	}
	for id := range st.gone {
		_, a := st.kept[id]
		_, b := need[id]
		if !a && !b {
			res.Bytes += idx.stored(id)
		}
	}
	if o.DryRun || len(old) == 0 {
		return res, nil
	}

	// Nothing is deleted before it is certain that its replacement is right.
	if idx, err = r.loadIndex(ctx, true); err != nil {
		return nil, err
	}
	have, err := r.listPacks(ctx, idx)
	if err != nil {
		return nil, err
	}
	for i := range old {
		if err := r.stripped(ctx, idx, have, old[i], made[i]); err != nil {
			return nil, fmt.Errorf("changing the backup of %s went wrong, so nothing was changed: %w", clockTime(old[i].Time), err)
		}
	}
	if err := held.check(ctx); err != nil {
		return nil, err
	}
	replaced := map[string]string{}
	var ids []string
	for i, n := range made {
		// An earlier try may have come this far.
		j := slices.IndexFunc(all, func(s Snapshot) bool { return s.Tree == n.Tree && s.Host == n.Host && s.Time.Equal(n.Time) })
		if j >= 0 {
			n.ID = all[j].ID
		} else {
			n.ID, n.Pinned = "", false
			js, err := json.Marshal(n)
			if err != nil {
				return nil, err
			}
			if n.ID, err = r.putMeta(ctx, "snapshot", "snapshots", js); err != nil {
				return nil, fmt.Errorf("writing the snapshot: %w", err)
			}
		}
		if old[i].Pinned {
			if err := r.pin(ctx, n.ID, true); err != nil {
				return nil, err
			}
		}
		ids = append(ids, old[i].ID)
		replaced[old[i].ID] = n.ID
	}
	if err := held.check(ctx); err != nil {
		return nil, err
	}
	return res, r.removeSnapshots(ctx, ids, replaced)
}

// stripped checks that a snapshot differs from the one it was made from only in
// what is missing, as counted, and that its data is stored as far as the old one's.
func (r *Repo) stripped(ctx context.Context, idx *index, have map[crypto.ID]int64, old, n *Snapshot) error {
	diff, err := r.diff(ctx, idx, old.Tree, n.Tree)
	if err != nil {
		return err
	}
	var files, bytes int64
	for _, d := range diff {
		switch {
		case d.Change != "removed":
			return fmt.Errorf("%s was %s", d.Path, d.Change)
		case d.Type == TypeFile:
			files, bytes = files+1, bytes+d.Size
		}
	}
	if files != old.Stats.Files-n.Stats.Files || bytes != old.Stats.Bytes-n.Stats.Bytes {
		return fmt.Errorf("%d files are missing instead of %d", files, old.Stats.Files-n.Stats.Files)
	}
	return r.whole(ctx, idx, have, n)
}

type stripper struct {
	r       *Repo
	ctx     context.Context
	idx     *index
	s       *saver
	ex      *excluder
	memo    map[stripKey]stripped
	dropped map[crypto.ID]stripped
	kept    map[crypto.ID]struct{} // blobs that are still needed
	gone    map[crypto.ID]struct{} // blobs of what is taken out
	tops    map[string]bool        // folded paths of the sources, and of the folders above them
	sources map[string]int64       // files taken out of each source, by folded path
}

// stripKey is all that the result for a folder depends on. Most folders are the
// same in most snapshots.
type stripKey struct {
	id   crypto.ID
	snap string
	sift *keepSet
	own  string
}

type stripped struct {
	id                           crypto.ID // of what is left
	left                         int       // entries
	files, dirs, bytes, personal int64     // taken out
}

func (a *stripped) add(b stripped) {
	a.files, a.dirs, a.bytes, a.personal = a.files+b.files, a.dirs+b.dirs, a.bytes+b.bytes, a.personal+b.personal
}

// snapshot returns what replaces s, or nil if nothing in it matches.
func (st *stripper) snapshot(s *Snapshot) (*Snapshot, error) {
	st.tops, st.sources = map[string]bool{"": true}, map[string]int64{}
	paths := make([]string, len(s.Sources))
	for i, src := range s.Sources {
		p, err := snapshotPath(s.OS, src)
		if err != nil {
			return nil, err
		}
		p = st.ex.fold(strings.TrimSuffix(p, "/"))
		paths[i] = p
		for ; p != "" && p != "/" && p != "."; p = path.Dir(p) {
			st.tops[p] = true
		}
	}
	c, err := st.tree(s.Tree, "", scope{})
	if err != nil {
		return nil, err
	}
	if c.id == s.Tree {
		return nil, nil
	}
	st.sources[""] = c.files // for the root folder of everything but Windows
	n := *s
	n.Tree = c.id
	n.Excludes = slices.Clone(s.Excludes)
	for _, p := range st.ex.texts {
		if !slices.Contains(n.Excludes, p) {
			n.Excludes = append(n.Excludes, p)
		}
	}
	// The next backup is compared with these figures. Without the change, it
	// would look as if somebody had deleted the files.
	n.Stats.Files -= c.files
	n.Stats.Dirs -= c.dirs
	n.Stats.Bytes -= c.bytes
	n.Stats.Excluded += c.files
	n.Stats.FilesUnchanged = max(0, n.Stats.FilesUnchanged-c.files)
	n.Stats.Personal = max(0, n.Stats.Personal-c.personal)
	n.Stats.PersonalNew = min(n.Stats.PersonalNew, n.Stats.Personal)
	n.Stats.PersonalChanged = min(n.Stats.PersonalChanged, n.Stats.Personal)
	n.Stats.Sources = slices.Clone(s.Stats.Sources)
	for i := range n.Stats.Sources {
		src := &n.Stats.Sources[i]
		if j := slices.Index(s.Sources, src.Path); j >= 0 {
			src.Files = max(0, src.Files-st.sources[paths[j]])
			src.New, src.Changed = min(src.New, src.Files), min(src.Changed, src.Files)
		}
	}
	return &n, nil
}

func (st *stripper) tree(id crypto.ID, snap string, in scope) (stripped, error) {
	top := st.tops[st.ex.fold(snap)]
	key := stripKey{id: id, snap: snap, sift: in.sift}
	if in.up != nil {
		key.own = fmt.Sprint(in.up.own)
	}
	if c, ok := st.memo[key]; ok && !top {
		return c, nil
	}
	if err := st.ctx.Err(); err != nil {
		return stripped{}, err
	}
	t, err := st.r.loadTree(st.ctx, st.idx, id)
	if err != nil {
		return stripped{}, err
	}
	entries := make([]*fsEntry, len(t.Nodes))
	for i, n := range t.Nodes {
		entries[i] = &fsEntry{name: n.name(), typ: n.Type, size: n.Size}
	}
	names := st.ex.look(in.up, entries)
	c, changed := stripped{id: id}, false
	var left []*node
	for _, n := range t.Nodes {
		snap := snap + "/" + n.name()
		var why string
		var next scope
		fixed := st.tops[st.ex.fold(snap)]
		if !fixed { // or else the user chose to back it up
			why, next.sift = st.ex.enter(in.sift, names, "", snap, n.name(), n.Type == TypeDir)
			next.up = names
		}
		if why != "" {
			d, err := st.drop(n)
			if err != nil {
				return stripped{}, err
			}
			c.add(d)
			changed = true
			continue
		}
		if n.Type == TypeDir {
			d, err := st.tree(n.Subtree, snap, next)
			if err != nil {
				return stripped{}, err
			}
			c.add(d)
			if next.sift != nil && d.left == 0 {
				c.dirs++
				st.gone[n.Subtree] = struct{}{}
				changed = true
				continue
			}
			if d.id != n.Subtree {
				own := *n
				own.Subtree = d.id
				n, changed = &own, true
			}
			if fixed {
				st.sources[st.ex.fold(snap)] = d.files
			}
		}
		for _, b := range n.Content {
			st.kept[b] = struct{}{}
		}
		left = append(left, n)
	}
	c.left = len(left)
	mark := st.kept
	if changed {
		mark = st.gone
		if c.id, err = st.s.saveTree(left); err != nil {
			return stripped{}, err
		}
	}
	mark[id] = struct{}{}
	for _, p := range t.Parts {
		mark[p] = struct{}{}
	}
	st.memo[key] = c
	return c, nil
}

// drop counts what is taken out with an entry.
func (st *stripper) drop(n *node) (stripped, error) {
	switch n.Type {
	case TypeFile:
		for _, b := range n.Content {
			st.gone[b] = struct{}{}
		}
		c := stripped{files: 1, bytes: n.Size}
		if isPersonal(n.name()) {
			c.personal = 1
		}
		return c, nil
	case TypeDir:
	default:
		return stripped{}, nil
	}
	if c, ok := st.dropped[n.Subtree]; ok {
		return c, nil
	}
	t, err := st.r.loadTree(st.ctx, st.idx, n.Subtree)
	if err != nil {
		return stripped{}, err
	}
	c := stripped{dirs: 1}
	for _, k := range t.Nodes {
		d, err := st.drop(k)
		if err != nil {
			return stripped{}, err
		}
		c.add(d)
	}
	st.gone[n.Subtree] = struct{}{}
	for _, p := range t.Parts {
		st.gone[p] = struct{}{}
	}
	st.dropped[n.Subtree] = c
	return c, nil
}

// ---- what fills the history ----

// HistoryUsage says what earlier versions and deleted files take.
type HistoryUsage struct {
	Snapshots int           `json:"snapshots"`
	Oldest    time.Time     `json:"oldest"`
	Bytes     int64         `json:"bytes"`     // stored for the newest backups
	OldBytes  int64         `json:"old_bytes"` // stored only for earlier ones
	Items     []HistoryItem `json:"items"`     // of one computer, largest first
}

// HistoryItem is a file, or a folder without the items inside it.
type HistoryItem struct {
	Path     string `json:"path"` // native
	Dir      bool   `json:"dir"`
	Files    int64  `json:"files"`    // with old versions
	Versions int    `json:"versions"` // the most that one of them has, without the current one
	Bytes    int64  `json:"bytes"`
	Gone     bool   `json:"gone"` // it is not in the newest backup
}

// HistoryUsage finds the files of a computer (empty: this one) whose old
// versions take the most space.
func (r *Repo) HistoryUsage(ctx context.Context, host string) (*HistoryUsage, error) {
	if host == "" {
		host, _ = os.Hostname()
	}
	all, err := r.Snapshots(ctx) // newest first
	if err != nil {
		return nil, err
	}
	u := &HistoryUsage{Snapshots: len(all), Items: []HistoryItem{}}
	if len(all) == 0 {
		return u, nil
	}
	return u, r.withIndex(ctx, func(idx *index) error { return r.historyUsage(ctx, idx, host, all, u) })
}

func (r *Repo) historyUsage(ctx context.Context, idx *index, host string, all []Snapshot, u *HistoryUsage) error {
	*u = HistoryUsage{Snapshots: len(all), Items: []HistoryItem{}}
	var newest, older []Snapshot
	groups := map[string]bool{}
	for _, s := range all {
		if u.Oldest.IsZero() || s.Time.Before(u.Oldest) {
			u.Oldest = s.Time
		}
		k := s.Host + "\x00" + strings.Join(s.Sources, "\x00")
		if !groups[k] {
			groups[k] = true
			newest = append(newest, s)
		} else {
			older = append(older, s)
		}
	}
	seen, _, err := r.used(ctx, idx, newest, true, nil)
	if err != nil {
		return err
	}
	for id := range seen {
		u.Bytes += idx.stored(id)
	}
	type sum struct {
		files, bytes int64
		versions     int
	}
	files := map[string]*sum{}
	take := func(id crypto.ID) (n int64) {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			n = idx.stored(id)
			u.OldBytes += n
		}
		return n
	}
	var walk func(id crypto.ID, dir string, mine bool) error
	walk = func(id crypto.ID, dir string, mine bool) error {
		if _, ok := seen[id]; ok {
			return nil // with everything in it
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := r.loadTree(ctx, idx, id)
		if err != nil && isMissing(err) {
			return err
		}
		take(id)
		if err != nil {
			return nil // damaged; Check tells about it
		}
		for _, p := range t.Parts {
			take(p)
		}
		for _, n := range t.Nodes {
			p := dir + "/" + n.name()
			if n.Type == TypeDir {
				if err := walk(n.Subtree, p, mine); err != nil {
					return err
				}
				continue
			}
			var bytes int64
			for _, c := range n.Content {
				bytes += take(c)
			}
			if bytes > 0 && mine {
				f := files[p]
				if f == nil {
					f = &sum{files: 1}
					files[p] = f
				}
				f.bytes += bytes
				f.versions++
			}
		}
		return nil
	}
	for _, s := range older {
		if err := walk(s.Tree, "", s.Host == host); err != nil {
			return err
		}
	}

	// What is too small to be listed counts for the folder around it.
	least := max(u.OldBytes/100, 1)
	list := func(p string, s *sum, dir bool) error {
		native, err := NativePath(p)
		if err != nil {
			native = p
		}
		it := HistoryItem{Path: native, Dir: dir, Files: s.files, Versions: s.versions, Bytes: s.bytes, Gone: true}
		for _, sn := range newest {
			if sn.Host == host {
				_, err := r.lookupIn(ctx, idx, &sn, p)
				if err == nil {
					it.Gone = false
				} else if !errors.Is(err, ErrNotFound) {
					return err
				}
			}
		}
		u.Items = append(u.Items, it)
		return nil
	}
	levels := map[int]map[string]*sum{}
	deepest := 0
	up := func(p string, s *sum) {
		dir := path.Dir(p)
		n := strings.Count(dir, "/")
		if dir == "/" {
			n = 0
		}
		if levels[n] == nil {
			levels[n] = map[string]*sum{}
		}
		d := levels[n][dir]
		if d == nil {
			d = &sum{}
			levels[n][dir] = d
		}
		d.files, d.bytes, d.versions = d.files+s.files, d.bytes+s.bytes, max(d.versions, s.versions)
		deepest = max(deepest, n)
	}
	for p, s := range files {
		if s.bytes < least {
			up(p, s)
		} else if err := list(p, s, false); err != nil {
			return err
		}
	}
	for n := deepest; n > 0; n-- {
		for p, s := range levels[n] {
			if s.bytes < least {
				up(p, s)
			} else if err := list(p, s, true); err != nil {
				return err
			}
		}
	}
	slices.SortFunc(u.Items, func(a, b HistoryItem) int { return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Path, b.Path)) })
	return nil
}
