package repo

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"stowaway/internal/storage"
)

// TestStress plays two computers that share one backup for a random year: files
// change, processes die, clocks jump, somebody deletes things at the provider,
// and people change their mind. After every step the backups must be exactly
// those that a simple model says, and hold exactly what was on the disk.
//
// It is short by default. STOWAWAY_STRESS=10m go test -run TestStress looks harder,
// and STOWAWAY_SEED repeats one run.
func TestStress(t *testing.T) {
	limit, _ := time.ParseDuration(os.Getenv("STOWAWAY_STRESS"))
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("STOWAWAY_SEED"); s != "" {
		fmt.Sscan(s, &seed)
	}
	end := time.Now().Add(limit)
	total := map[string]int{}
	for i := 0; i < 3 || time.Now().Before(end); i++ {
		w := newWorld(t, seed)
		w.run(120)
		for k, n := range w.count {
			total[k] += n
		}
		if t.Failed() || os.Getenv("STOWAWAY_SEED") != "" {
			break
		}
		seed++
	}
	t.Logf("%v", total)
}

type world struct {
	t      *testing.T
	seed   uint64
	rng    *rand.Rand
	m      *storage.Mem
	clock  atomic.Int64
	pcs    []*pc
	model  map[string]*saved // snapshots that must be there
	gone   map[string]*saved // removed on purpose
	by     map[string]string // removed snapshot -> the one without some files that took its place
	log    []string
	count  map[string]int
	serial int
}

type pc struct {
	host, dir, cache string
	r                *Repo
}

type saved struct {
	host   string
	time   time.Time
	files  map[string]string // path below the source to content
	pinned bool
	doubt  time.Time // it died being brought back, so a record may still say that it was removed
}

func newWorld(t *testing.T, seed uint64) *world {
	w := &world{t: t, seed: seed, rng: rand.New(rand.NewPCG(seed, 7)), m: storage.NewMem(),
		model: map[string]*saved{}, gone: map[string]*saved{}, by: map[string]string{}, count: map[string]int{}}
	w.clock.Store(time.Now().UnixNano())
	testRepo(t, w.m)
	w.m.List(ctx, "locks/", func(i storage.Info) error { return w.m.Delete(ctx, i.Key) })
	for _, h := range []string{"a", "b"} {
		p := &pc{host: h, dir: filepath.Join(t.TempDir(), "files"), cache: t.TempDir()}
		if err := os.MkdirAll(p.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		w.pcs = append(w.pcs, p)
		w.open(p)
		for range 6 {
			w.edit(p)
		}
	}
	return w
}

func (w *world) now() time.Time { return time.Unix(0, w.clock.Load()) }

func (w *world) open(p *pc) {
	r, err := Open(ctx, w.m, OpenOptions{Unlock: Unlock{Passphrase: pass}, CacheDir: p.cache})
	if err != nil {
		w.fatal("open: %v", err)
	}
	r.now, r.storageTime = w.now, w.now
	p.r = r
}

func (w *world) fatal(format string, args ...any) {
	w.t.Helper()
	w.t.Fatalf("STOWAWAY_SEED=%d: %s\nsteps:\n  %s", w.seed, fmt.Sprintf(format, args...), strings.Join(w.log[max(0, len(w.log)-40):], "\n  "))
}

func (w *world) say(format string, args ...any) {
	w.log = append(w.log, w.now().Format("2006-01-02 15:04 ")+fmt.Sprintf(format, args...))
}

func (w *world) data() []byte {
	w.serial++
	b := []byte(fmt.Sprintf("content %d of %d ", w.serial, w.seed))
	switch w.rng.IntN(6) {
	case 0:
		return nil
	case 1:
		return append(b, random(200_000+w.rng.IntN(300_000), uint64(w.serial))...)
	case 2:
		return bytes.Repeat([]byte("same "), 30_000+w.rng.IntN(5)) // seen before
	}
	return append(b, random(w.rng.IntN(3000), uint64(w.serial))...)
}

func read(p *pc) map[string]string {
	out := map[string]string{}
	filepath.WalkDir(p.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(path)
			rel, _ := filepath.Rel(p.dir, path)
			out[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	return out
}

// edit changes one thing in the files of a computer.
func (w *world) edit(p *pc) {
	name := []string{"a", "b", "c", "dir/a", "dir/b", "dir/sub/x", "dir/sub/y", "other/z", "d.docx", "e.vhd"}[w.rng.IntN(10)]
	path := filepath.Join(p.dir, filepath.FromSlash(name))
	put := func(path string, b []byte) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			w.fatal("%v", err)
		}
		os.Chtimes(path, w.now(), w.now())
	}
	old, err := os.ReadFile(path)
	switch k := w.rng.IntN(8); {
	case k == 0:
		os.Remove(path)
	case k == 1:
		os.RemoveAll(filepath.Dir(path))
		os.MkdirAll(p.dir, 0o755)
	case k == 2 && err == nil:
		to := filepath.Join(p.dir, "moved")
		os.Remove(to)
		os.Rename(path, to)
	case k == 3 && err == nil:
		put(path, append(old, w.data()...))
	case k == 4 && len(old) > 0: // the same size
		old[w.rng.IntN(len(old))] ^= 1
		put(path, old)
	case k == 5 && len(old) > 1000 && runtime.GOOS == "windows": // even the same date
		fi, _ := os.Stat(path)
		old[w.rng.IntN(len(old))] ^= 1
		put(path, old)
		os.Chtimes(path, fi.ModTime(), fi.ModTime())
	default:
		put(path, w.data())
	}
}

// dying runs fn while the process or its connection dies after some writes.
func (w *world) dying(fn func() error) error {
	n, dead := int64(w.rng.IntN(12)), errors.New("power failure")
	var writes atomic.Int64
	w.m.SetHook(func(op, key string) error {
		if (op == "put" || op == "delete") && writes.Add(1) > n {
			return dead
		}
		return nil
	})
	defer func() { w.m.SetHook(nil); w.unlock() }()
	return fn()
}

func (w *world) backup(p *pc, die bool) {
	want := read(p)
	o := BackupOptions{Sources: []string{p.dir}, NoDefaultExcludes: true, Host: p.host, ForceRehash: w.rng.IntN(6) == 0}
	locked := ""
	if names := slices.Sorted(maps.Keys(want)); len(names) > 0 && w.rng.IntN(4) == 0 {
		// The last version known has to take its place.
		locked = names[w.rng.IntN(len(names))]
		var last *saved
		unclear := false
		for _, s := range w.model {
			if s.host != p.host {
				continue
			}
			c := 1
			if last != nil {
				c = cmp.Or(s.time.Compare(last.time), len(s.files)-len(last.files))
			}
			if c == 0 && s.files[locked] != last.files[locked] {
				unclear = true
			} else if c > 0 {
				last, unclear = s, false
			}
		}
		if unclear { // two of the same date that have as much
			w.count["unclear"]++
			w.clock.Add(int64(time.Second))
			return
		}
		// Whether an unchanged file is opened at all is up to the backup.
		if last != nil && last.files[locked] == want[locked] {
			if _, ok := last.files[locked]; !ok {
				delete(want, locked)
			}
		} else if last != nil {
			if old, ok := last.files[locked]; ok {
				want[locked] = old
			} else {
				delete(want, locked)
			}
		} else {
			delete(want, locked)
		}
		full := filepath.Join(p.dir, filepath.FromSlash(locked))
		testHookOpen = func(path string) error {
			if path == full {
				return errors.New("the file is locked")
			}
			return nil
		}
		defer func() { testHookOpen = nil }()
	}
	w.clock.Add(int64(time.Second))
	var s *Snapshot
	do := func() (err error) { s, err = p.r.Backup(ctx, o); return err }
	var err error
	if die {
		err = w.dying(do)
	} else {
		err = do()
	}
	w.say("%s backs up (dying %v, locked %q): %v", p.host, die, locked, err)
	switch {
	case err == nil:
		w.model[s.ID] = &saved{host: p.host, time: s.Time, files: want}
	case !die:
		w.fatal("backup: %v", err)
	default:
		w.settle(want, p.host)
	}
}

// strip takes something out of all old backups of a computer.
func (w *world) strip(p *pc) {
	pat := []string{"*.docx", "dir/", "sub/", "b", "other/z", "moved"}[w.rng.IntN(6)]
	full := map[string]string{"dir/": filepath.Join(p.dir, "dir") + string(filepath.Separator)}[pat]
	if full == "" {
		full = pat
	}
	without := func(files map[string]string) map[string]string {
		out := maps.Clone(files)
		maps.DeleteFunc(out, func(name, _ string) bool {
			switch pat {
			case "*.docx":
				return strings.HasSuffix(name, ".docx")
			case "dir/":
				return strings.HasPrefix(name, "dir/")
			case "sub/":
				return strings.Contains(name, "/sub/")
			case "b":
				return name == "b" || strings.HasSuffix(name, "/b")
			}
			return name == pat
		})
		return out
	}
	empty, least := false, 0
	want := map[string]map[string]string{} // by snapshot
	for id, s := range w.model {
		if s.host == p.host {
			want[id] = without(s.files)
			if len(want[id]) < len(s.files) {
				least++ // others may lose an empty folder, which the model does not know
				empty = empty || len(want[id]) == 0
			}
		}
	}
	o := StripOptions{Excludes: []string{full}, Host: p.host}
	plan, err := p.r.Strip(ctx, StripOptions{Excludes: o.Excludes, Host: p.host, DryRun: true})
	if empty != (err != nil) || err == nil && (plan.Snapshots < least || plan.Snapshots > len(want)) {
		w.fatal("strip of %s: %+v %v, want %d", pat, plan, err, least)
	}
	die := w.rng.IntN(3) == 0
	do := func() (err error) { _, err = p.r.Strip(ctx, o); return err }
	if die {
		err = w.dying(do)
	} else {
		err = do()
	}
	w.say("%s takes %s out of %d backups (dying %v): %v", p.host, pat, least, die, err)
	if empty {
		return
	}
	if err != nil && !die {
		w.fatal("strip: %v", err)
	}
	// What is new must be one of the old ones without those files.
	for _, p := range w.pcs {
		w.open(p)
	}
	snaps, err := p.r.Snapshots(ctx)
	if err != nil {
		w.fatal("%v", err)
	}
	there, made, pins := map[string]bool{}, map[string]string{}, map[string]bool{}
	for i := range snaps {
		s := &snaps[i]
		there[s.ID], pins[s.ID] = true, s.Pinned
		if w.model[s.ID] != nil {
			continue
		}
		has := w.contents(p, s)
		for _, exact := range []bool{true, false} { // it can die before it pins the new one
			for id := range want { // two may have the same date
				o := w.model[id]
				if w.model[s.ID] == nil && made[id] == "" && o.time.Equal(s.Time) && maps.Equal(has, want[id]) && (!exact || o.pinned == s.Pinned) {
					w.model[s.ID] = &saved{host: p.host, time: s.Time, files: want[id], pinned: s.Pinned}
					made[id] = s.ID
				}
			}
		}
		if w.model[s.ID] == nil {
			w.fatal("snapshot %s was made from nothing known", s.ID[:6])
		}
	}
	// An earlier try, or another one, may have made what is needed already. It
	// takes over the pin, and only then.
	for id := range want {
		if made[id] != "" || there[id] && !die {
			continue
		}
		for other, s := range w.model {
			if other != id && there[other] && s.time.Equal(w.model[id].time) && s.host == p.host && maps.Equal(s.files, want[id]) &&
				(made[id] == "" || pins[other] && !pins[made[id]]) {
				made[id] = other
			}
		}
		if other := made[id]; other != "" && w.model[id].pinned && pins[other] {
			w.model[other].pinned = true
		}
	}
	for id := range want {
		if there[id] {
			if !die && len(want[id]) < len(w.model[id].files) {
				w.fatal("%s still has %s", id, pat)
			}
			if die {
				w.model[id].doubt = w.now() // it may be on record as removed
			}
			continue
		}
		if made[id] == "" || w.model[id].pinned && !pins[made[id]] {
			w.fatal("nothing took the place of %s", id)
		}
		w.remove([]string{id})
		w.by[id] = made[id]
	}
}

// unlock removes what a dead process left. Its locks would expire by themselves.
func (w *world) unlock() {
	w.m.SetHook(nil)
	w.m.List(ctx, "locks/", func(i storage.Info) error { return w.m.Delete(ctx, i.Key) })
}

// settle makes the model follow an operation that died: it may have come far
// enough, or not. Whatever is there must still be right.
func (w *world) settle(want map[string]string, host string) {
	for _, p := range w.pcs { // the process is gone, and with it what it knew
		w.open(p)
	}
	snaps, err := w.pcs[0].r.Snapshots(ctx)
	if err != nil {
		w.fatal("%v", err)
	}
	there := map[string]bool{}
	for _, s := range snaps {
		there[s.ID] = true
		switch {
		case w.model[s.ID] != nil:
		case w.gone[s.ID] != nil:
			w.model[s.ID] = w.gone[s.ID]
			delete(w.gone, s.ID)
		case want != nil && s.Host == host:
			w.model[s.ID] = &saved{host: host, time: s.Time, files: want}
		default:
			w.fatal("snapshot %s came from nowhere", s.ID)
		}
		w.model[s.ID].pinned = s.Pinned
	}
	for id, s := range w.model {
		if !there[id] {
			if w.gone[id] == nil && want != nil {
				w.fatal("a backup that died took snapshot %s with it", id)
			}
			w.gone[id] = s
			delete(w.model, id)
		}
	}
}

func (w *world) remove(ids []string) {
	for _, id := range ids {
		if w.model[id] == nil {
			w.fatal("removed %s, which was not there", id)
		}
		w.gone[id] = w.model[id]
		delete(w.model, id)
		delete(w.by, id)
	}
}

func (w *world) policy() Policy {
	return []Policy{{Last: 1}, {Last: 3}, DefaultPolicy, {Within: 30 * days}, {Within: 2 * days, Daily: 7}, {Weekly: 2, Monthly: 2}, {}}[w.rng.IntN(7)]
}

func (w *world) step() {
	p := w.pcs[w.rng.IntN(2)]
	other := w.pcs[1]
	if p == other {
		other = w.pcs[0]
	}
	w.clock.Add(int64(time.Second)) // nothing ever happens at the very same time
	ids := slices.Sorted(maps.Keys(w.model))
	k := w.rng.IntN(103)
	name := ""
	switch {
	case k < 20:
		name = "edit"
		for range 1 + w.rng.IntN(4) {
			w.edit(p)
		}
		return
	case k < 42:
		name = "backup"
		w.backup(p, false)
	case k < 50:
		name = "dying backup"
		w.backup(p, true)
	case k < 62:
		name = "wait"
		w.clock.Add(int64(time.Duration(w.rng.IntN(300)) * time.Hour))
	case k < 70:
		name = "forget"
		pol := w.policy()
		res, err := p.r.Forget(ctx, pol, ForgetOptions{Host: []string{"", p.host}[w.rng.IntN(2)]})
		if err != nil {
			w.fatal("forget: %v", err)
		}
		var gone []string
		for _, s := range res.Remove {
			if w.model[s.ID].pinned {
				w.fatal("forgot a pinned snapshot")
			}
			gone = append(gone, s.ID)
		}
		w.say("%s forgets %d by %+v", p.host, len(gone), pol)
		w.remove(gone)
	case k < 80:
		name = "prune"
		_, err := p.r.Prune(ctx, PruneOptions{})
		w.say("%s prunes: %v", p.host, err)
		if err != nil && len(w.model) > 0 { // without any snapshot it refuses
			w.fatal("prune: %v", err)
		}
		for _, s := range w.model {
			if err == nil && w.now().Sub(s.doubt) > 40*days {
				s.doubt = time.Time{}
			}
		}
	case k < 84:
		name = "dying prune"
		err := w.dying(func() error { _, err := p.r.Prune(ctx, PruneOptions{}); return err })
		w.say("%s dies pruning: %v", p.host, err)
		w.settle(nil, "")
	case k < 87 && len(ids) > 1:
		name = "remove"
		id := ids[w.rng.IntN(len(ids))]
		w.say("%s removes %s", p.host, id[:6])
		if err := p.r.RemoveSnapshots(ctx, []string{id}); err != nil {
			w.fatal("remove: %v", err)
		}
		w.remove([]string{id})
	case k < 93:
		name = "undelete"
		list, err := p.r.RemovedSnapshots(ctx, 0)
		if err != nil {
			w.fatal("%v", err)
		}
		if len(list) == 0 {
			return
		}
		id := list[w.rng.IntN(len(list))].Snapshot.ID
		if w.gone[id] == nil {
			w.fatal("offers to bring back %s", id)
		}
		if w.rng.IntN(3) == 0 {
			err = w.dying(func() error { return p.r.RestoreRemoved(ctx, []string{id}) })
			w.say("%s dies bringing %s back: %v", p.host, id[:6], err)
			w.settle(nil, "")
			// Either may be on record as removed although it is there. A prune
			// notices, but only after a while: see dropRemovals.
			for _, id := range []string{id, w.by[id]} {
				if w.model[id] != nil {
					w.model[id].doubt = w.now()
				}
			}
			break
		}
		err = p.r.RestoreRemoved(ctx, []string{id})
		w.say("%s brings %s back: %v", p.host, id[:6], err)
		if err != nil {
			w.fatal("it was offered, but: %v", err)
		}
		w.model[id] = w.gone[id]
		w.model[id].pinned = true
		delete(w.gone, id)
		if by := w.by[id]; w.model[by] != nil {
			w.remove([]string{by})
		}
	case k < 95 && len(ids) > 0:
		name = "pin"
		id := ids[w.rng.IntN(len(ids))]
		on := w.rng.IntN(3) == 0
		w.say("%s pins %s: %v", p.host, id[:6], on)
		if err := p.r.Pin(ctx, id, on); err != nil {
			w.fatal("pin: %v", err)
		}
		w.model[id].pinned = on
	case k < 97 && len(ids) > 0:
		name = "vandal"
		if _, err := p.r.Snapshots(ctx); err != nil { // so that it knows them
			w.fatal("%v", err)
		}
		id := ids[w.rng.IntN(len(ids))]
		if !w.model[id].doubt.IsZero() {
			return
		}
		w.say("somebody deletes %s", id[:6])
		w.m.Delete(ctx, "snapshots/"+id)
		w.open(p)
		if _, err := p.r.Snapshots(ctx); err != nil {
			w.fatal("%v", err)
		}
	case k >= 100:
		name = "strip"
		w.strip(p)
	case k < 98:
		name = "new cache"
		os.RemoveAll(p.cache)
		w.open(p)
	default:
		name = "together"
		w.together(p, other)
	}
	w.count[name]++
	w.look(p, w.rng.IntN(5) == 0)
}

// together lets both computers back up at the same time while one also prunes.
func (w *world) together(p, other *pc) {
	w.clock.Add(int64(time.Second))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, p := range []*pc{p, other} {
		wg.Go(func() {
			want := read(p)
			s, err := p.r.Backup(ctx, BackupOptions{Sources: []string{p.dir}, NoDefaultExcludes: true, Host: p.host})
			mu.Lock()
			defer mu.Unlock()
			w.say("%s backs up next to the other: %v", p.host, err)
			if err == nil {
				w.model[s.ID] = &saved{host: p.host, time: s.Time, files: want}
			}
		})
	}
	third := &pc{cache: w.t.TempDir()}
	w.open(third)
	wg.Go(func() {
		_, err := third.r.Prune(ctx, PruneOptions{})
		mu.Lock()
		defer mu.Unlock()
		w.say("a third one prunes meanwhile: %v", err)
	})
	wg.Wait()
}

// look compares the backup with the model.
func (w *world) look(p *pc, thorough bool) {
	snaps, err := p.r.Snapshots(ctx)
	if err != nil {
		w.fatal("snapshots: %v", err)
	}
	var have []string
	for _, s := range snaps {
		have = append(have, s.ID)
		if m := w.model[s.ID]; m != nil && m.pinned != s.Pinned {
			w.fatal("%s: pinned %v", s.ID[:6], s.Pinned)
		}
	}
	slices.Sort(have)
	if want := slices.Sorted(maps.Keys(w.model)); !slices.Equal(have, want) {
		w.fatal("there are %v, want %v", have, want)
	}
	if !thorough {
		if len(snaps) > 0 {
			w.compare(p, &snaps[w.rng.IntN(len(snaps))])
		}
		return
	}
	res, err := p.r.Check(ctx, CheckOptions{ReadData: true})
	if err != nil || !res.OK() {
		w.fatal("check: %v %+v", err, res)
	}
	phone := &pc{host: p.host} // has no index, so it looks around with the maps
	w.open(phone)
	for i := range snaps {
		w.compare(p, &snaps[i])
		w.compare(phone, &snaps[i])
		w.searchAll(phone, &snaps[i])
	}
	w.count["thorough look"]++
}

// contents reads all files of a snapshot.
func (w *world) contents(p *pc, s *Snapshot) map[string]string {
	root, err := SnapshotPath(s.Sources[0])
	if err != nil {
		w.fatal("%v", err)
	}
	got := map[string]string{}
	var walk func(dir string)
	walk = func(dir string) {
		list, err := p.r.List(ctx, s.ID, dir)
		if err != nil {
			w.fatal("listing %s in %s: %v", dir, s.ID[:6], err)
		}
		for _, e := range list {
			if e.Type == TypeDir {
				walk(e.Path)
				continue
			}
			f, _, err := p.r.OpenFile(ctx, s.ID, e.Path)
			if err != nil {
				w.fatal("%s in %s: %v", e.Path, s.ID[:6], err)
			}
			b, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				w.fatal("%s in %s: %v", e.Path, s.ID[:6], err)
			}
			got[strings.TrimPrefix(e.Path, root+"/")] = string(b)
		}
	}
	walk(root)
	return got
}

// searchAll checks that a search finds every file of a snapshot, and no other.
func (w *world) searchAll(p *pc, s *Snapshot) {
	root, err := SnapshotPath(s.Sources[0])
	if err != nil {
		w.fatal("%v", err)
	}
	list, err := p.r.Search(ctx, s.ID, "*", 1<<20)
	if err != nil {
		w.fatal("searching %s: %v", s.ID[:6], err)
	}
	n, want := 0, w.model[s.ID].files
	for _, e := range list {
		if e.Type == TypeDir {
			continue
		}
		n++
		if _, ok := want[strings.TrimPrefix(e.Path, root+"/")]; !ok {
			w.fatal("a search in %s finds %s, which is not in it", s.ID[:6], e.Path)
		}
	}
	if n != len(want) {
		w.fatal("a search in %s finds %d files of %d", s.ID[:6], n, len(want))
	}
}

func (w *world) compare(p *pc, s *Snapshot) {
	want, got := w.model[s.ID].files, w.contents(p, s)
	if !maps.Equal(got, want) {
		for _, k := range slices.Sorted(maps.Keys(want)) {
			if g, ok := got[k]; g != want[k] || !ok {
				w.say("%s: there %v, %.40q, want %.40q", k, ok, g, want[k])
			}
		}
		for k := range got {
			if _, ok := want[k]; !ok {
				w.say("%s should not be there", k)
			}
		}
		w.fatal("snapshot %s of %s holds something else than was on the disk", s.ID[:6], s.Host)
	}
}

func (w *world) run(steps int) {
	for range steps {
		w.step()
	}
	w.backup(w.pcs[0], false)
	w.look(w.pcs[1], true)
}

// TestPolicyProperties checks applyPolicy against what people expect of it,
// written down in another way than the code.
func TestPolicyProperties(t *testing.T) {
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local)
	for round := range 4000 {
		var snaps []Snapshot
		at := now
		for i := range rng.IntN(60) {
			at = at.Add(-time.Duration(rng.IntN(1+[]int{2, 30, 400, 3000}[rng.IntN(4)])) * time.Hour).Add(-time.Second)
			s := Snapshot{ID: fmt.Sprint(i), Host: "h", Time: at}
			if rng.IntN(4) == 0 {
				s.Stats.Errors = 1
			}
			if rng.IntN(15) == 0 {
				s.Pinned = true
			}
			snaps = append(snaps, s)
		}
		pick := func(n int) int { return max(0, rng.IntN(2*n)-n) }
		p := Policy{Last: pick(5), Hourly: pick(10), Daily: pick(20), Weekly: pick(10), Monthly: pick(10), Yearly: pick(5), Within: time.Duration(pick(60)) * days}
		res := applyPolicy(snaps, p, now)
		kept := map[string]bool{}
		for _, s := range res.Keep {
			kept[s.ID] = true
		}
		fail := func(why string, s Snapshot) {
			t.Fatalf("round %d, %+v: %s: %s (%s, partial %v)\nkept %v of %d", round, p, why, s.ID, s.Time, s.Partial(), kept, len(snaps))
		}
		if len(res.Keep)+len(res.Remove) != len(snaps) {
			t.Fatal("some are neither kept nor removed")
		}
		firstWhole := true
		for i, s := range snaps {
			switch {
			case i == 0:
				if !kept[s.ID] {
					fail("the newest one is removed", s)
				}
			case s.Pinned && !kept[s.ID]:
				fail("a pinned one is removed", s)
			case p.IsZero() && !kept[s.ID]:
				fail("removed without a rule", s)
			case snaps[i-1].Time.After(now.Add(-p.Within)) && !kept[s.ID]:
				fail("what the files looked like in the period is removed", s)
			}
			if !s.Partial() && firstWhole {
				firstWhole = false
				if !kept[s.ID] {
					fail("the newest complete one is removed", s)
				}
			}
		}
		most := p.Last + 2
		for _, rule := range []struct {
			n int
			f func(time.Time) string
		}{
			{p.Hourly, func(t time.Time) string { return t.Format("2006010215") }},
			{p.Daily, func(t time.Time) string { return t.Format("20060102") }},
			{p.Weekly, func(t time.Time) string {
				return t.AddDate(0, 0, -(int(t.Weekday())+6)%7).Format("20060102") // its Monday
			}},
			{p.Monthly, func(t time.Time) string { return t.Format("200601") }},
			{p.Yearly, func(t time.Time) string { return t.Format("2006") }},
		} {
			most += 2 * rule.n
			var order []string
			in := map[string][]Snapshot{}
			for _, s := range snaps {
				b := rule.f(s.Time)
				if in[b] == nil {
					order = append(order, b)
				}
				in[b] = append(in[b], s)
			}
			for _, b := range order[:min(rule.n, len(order))] {
				whole := func(s Snapshot) bool { return !s.Partial() }
				isKept := func(s Snapshot) bool { return kept[s.ID] }
				if !slices.ContainsFunc(in[b], isKept) {
					fail("nothing left of "+b, in[b][0])
				}
				if slices.ContainsFunc(in[b], whole) && !slices.ContainsFunc(in[b], func(s Snapshot) bool { return whole(s) && isKept(s) }) {
					fail("nothing complete left of "+b, in[b][0])
				}
			}
		}
		if !p.IsZero() {
			for i, s := range snaps {
				if s.Pinned || i > 0 && now.Sub(snaps[i-1].Time) < p.Within {
					most++
				}
			}
			if len(res.Keep) > most {
				t.Fatalf("%+v keeps %d, which no rule asks for", p, len(res.Keep))
			}
		}
		if again := applyPolicy(res.Keep, p, now); len(again.Remove) > 0 {
			fail("the same policy at the same time removes more", again.Remove[0])
		}
	}
}

// TestPolicyOverYears cleans up every day, as computers do, not once at the end.
func TestPolicyOverYears(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, uint64(time.Now().UnixNano())))
	for range 6 {
		now := time.Date(2023, 1, 1, 9, 0, 0, 0, time.Local)
		var snaps, all []Snapshot
		for day := range 1300 {
			now = now.AddDate(0, 0, 1)
			if rng.IntN(5) == 0 {
				continue // the computer was off
			}
			for range 1 + rng.IntN(3) {
				s := Snapshot{ID: fmt.Sprint(day, "-", rng.Int()), Host: "h", Time: now.Add(time.Duration(rng.IntN(10*60)) * time.Minute)}
				if rng.IntN(3) == 0 {
					s.Stats.Errors = 1
				}
				snaps, all = append(snaps, s), append(all, s)
			}
			snaps = applyPolicy(snaps, DefaultPolicy, now.Add(11*time.Hour)).Keep
		}
		for format, since := range map[string]time.Time{"2006-01-02": now.AddDate(0, 0, -29), "2006-01": now.AddDate(0, -23, 0), "2006": now.AddDate(-9, 0, 0)} {
			whole := func(list []Snapshot) map[string]bool {
				out := map[string]bool{}
				for _, s := range list {
					if !s.Partial() && s.Time.Format(format) >= since.Format(format) {
						out[s.Time.Format(format)] = true
					}
				}
				return out
			}
			if want, got := whole(all), whole(snaps); !maps.Equal(want, got) {
				t.Errorf("%d complete backups are left of %d periods by %s", len(got), len(want), format)
			}
		}
	}
}
