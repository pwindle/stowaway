package repo

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

const days = 24 * time.Hour

func at(d time.Duration) func() time.Time { return func() time.Time { return time.Now().Add(d) } }

func content(t *testing.T, r *Repo, snap, file string) string {
	t.Helper()
	p, err := SnapshotPath(file)
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := r.OpenFile(ctx, snap, p)
	if err != nil {
		t.Fatalf("%s in %s: %v", file, snap, err)
	}
	defer f.Close()
	return string(must(io.ReadAll(f)))
}

// locked makes a file unreadable until the returned function is called.
func locked(t *testing.T, path string) func() {
	t.Helper()
	testHookOpen = func(p string) error {
		if p == path {
			return errors.New("the file is locked")
		}
		return nil
	}
	t.Cleanup(func() { testHookOpen = nil })
	return func() { testHookOpen = nil }
}

func kept(res *ForgetResult, s Snapshot) bool {
	for _, k := range res.Keep {
		if k.ID == s.ID {
			return true
		}
	}
	return false
}

// A computer was off for 40 days. What it held until this morning was replaced
// this morning, so "30 days" has to keep it for 30 days from now.
func TestPolicyAfterLongBreak(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	snaps := []Snapshot{{ID: "today", Time: now}, {ID: "before", Time: now.Add(-40 * 24 * time.Hour)}, {ID: "older", Time: now.Add(-41 * 24 * time.Hour)}}
	res := applyPolicy(snaps, Policy{Within: 30 * 24 * time.Hour}, now)
	if !kept(res, snaps[1]) || kept(res, snaps[2]) {
		t.Errorf("keeps %+v", res.Keep)
	}
}

// One backup was made while the clock was years ahead. The true newest one has
// to stay all the same.
func TestPolicyClockAhead(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	snaps := []Snapshot{{ID: "future", Time: now.Add(9 * 365 * 24 * time.Hour)}, {ID: "newest", Time: now}, {ID: "old", Time: now.Add(-24 * time.Hour)}}
	res := applyPolicy(snaps, Policy{Last: 1}, now)
	if !kept(res, snaps[1]) || kept(res, snaps[2]) {
		t.Errorf("keeps %+v", res.Keep)
	}
}

// The last backup of a day missed some files. The complete one of that day stays.
func TestPolicyPartialOfADay(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	old := now.Add(-10 * 24 * time.Hour)
	snaps := []Snapshot{{ID: "now", Time: now}, {ID: "partial", Time: old}, {ID: "complete", Time: old.Add(-time.Hour)}, {ID: "early", Time: old.Add(-2 * time.Hour)}}
	snaps[1].Stats.Errors = 3
	res := applyPolicy(snaps, Policy{Daily: 30}, now)
	if !kept(res, snaps[1]) || !kept(res, snaps[2]) || kept(res, snaps[3]) {
		t.Errorf("keeps %+v", res.Keep)
	}
}

// Computers that share a backup have their own ideas about old versions.
func TestForgetLeavesOtherComputers(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	for _, host := range []string{"a", "b", "a", "b"} {
		write(t, filepath.Join(src, "f"), []byte(host+time.Now().String()))
		must(r.Backup(ctx, BackupOptions{Sources: []string{src}, NoDefaultExcludes: true, Host: host}))
	}
	res := must(r.Forget(ctx, Policy{Last: 1}, ForgetOptions{Host: "a"}))
	if len(res.Remove) != 1 || res.Remove[0].Host != "a" || len(must(r.Snapshots(ctx))) != 3 {
		t.Errorf("removed %+v", res.Remove)
	}
}

// A laptop sleeps in the middle of a backup that relies on data nobody else
// needs. Meanwhile others take it for dead, and delete that data.
func TestSleepDuringBackup(t *testing.T) {
	m := storage.NewMem()
	a := testRepo(t, m)
	src := t.TempDir()
	keep, x := filepath.Join(src, "keep"), filepath.Join(src, "x")
	write(t, keep, []byte("keep"))
	write(t, x, random(200_000, 3))
	first := backup(t, a, src)
	os.Remove(x)
	backup(t, a, src)
	if err := a.RemoveSnapshots(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	write(t, x, random(200_000, 3)) // it is back, and its content still stored
	other, slept := reopen(t, m), false
	testHookRead = func(p string) {
		if p != x || slept {
			return
		}
		slept = true
		must(other.BreakLocks(ctx, true))
		must(other.Prune(ctx, PruneOptions{}))
		other.now = at(8 * days)
		must(other.Prune(ctx, PruneOptions{}))
	}
	defer func() { testHookRead = nil }()
	if _, err := a.Backup(ctx, BackupOptions{Sources: []string{src}, NoDefaultExcludes: true, Host: "test"}); !errors.Is(err, errLostLock) || !slept {
		t.Errorf("a snapshot was written although its data may be gone: %v", err)
	}
	testHookRead = nil
	backup(t, a, src) // "will succeed when run again"
	mustCheck(t, reopen(t, m))
	sameTree(t, src, restored(t, reopen(t, m), "latest", src))
}

// A file is locked. What takes its place must be its last known version, even if
// the list of folders was a different one then, and restoring has to say so.
func TestStaleVersionIsTheLastOne(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	a, b := t.TempDir(), t.TempDir()
	f := filepath.Join(a, "f")
	write(t, filepath.Join(b, "g"), []byte("g"))
	write(t, f, []byte("version 1"))
	backup(t, r, a)
	write(t, f, []byte("version 2 is longer"))
	backup(t, r, a, b)
	write(t, f, []byte("version 3, never backed up"))
	free := locked(t, f)
	s := must(r.Backup(ctx, BackupOptions{Sources: []string{a}, NoDefaultExcludes: true, Host: "test"}))
	if !s.Partial() || content(t, r, "latest", f) != "version 2 is longer" {
		t.Errorf("the backup holds %q", content(t, r, "latest", f))
	}
	res := must(r.Restore(ctx, RestoreOptions{Target: t.TempDir()}))
	if res.Stale != 1 || len(res.StaleFiles) != 1 {
		t.Errorf("restore does not tell that a file is older: %+v", res)
	}
	free()
	backup(t, r, a)
	if got := content(t, r, "latest", f); got != "version 3, never backed up" {
		t.Errorf("the next backup holds %q", got)
	}
}

// One backup was made with the clock years ahead.
func TestSnapshotFromTheFuture(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	f := filepath.Join(src, "f")
	write(t, f, []byte("version 1"))
	r.now = at(5 * 365 * days)
	future := backup(t, r, src)
	r.now = time.Now
	write(t, f, []byte("version 2 is longer"))
	good := backup(t, r, src)
	if good.Parent != future.ID {
		t.Error("the only earlier backup was not used")
	}
	if got := content(t, r, "latest", f); got != "version 2 is longer" {
		t.Errorf("latest holds %q", got)
	}
	write(t, f, []byte("version 3, never backed up"))
	free := locked(t, f)
	must(r.Backup(ctx, BackupOptions{Sources: []string{src}, NoDefaultExcludes: true, Host: "test"}))
	free()
	if got := content(t, r, "latest", f); got != "version 2 is longer" {
		t.Errorf("kept %q for the locked file", got)
	}
	for _, p := range []Policy{{Last: 1}, DefaultPolicy, {Within: 30 * days}} {
		if res := applyPolicy(must(r.Snapshots(ctx)), p, time.Now().Add(3*days)); !kept(res, *good) {
			t.Errorf("%+v removes the only complete backup of version 2", p)
		}
	}
}

// Renaming a file in case only does not begin a new history on Windows.
func TestVersionsAfterCaseRename(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	for i, name := range []string{"report.txt", "report.txt", "Report.txt"} {
		plant(t, r, "windows", func(s *saver) crypto.ID {
			c := must(s.save(crypto.Data, []byte(strings.Repeat("x", i+1))))
			return must(s.saveTree([]*node{{Name: name, Type: TypeFile, Size: int64(i + 1), Content: []crypto.ID{c}}}))
		})
	}
	if v := must(r.Versions(ctx, "/Report.txt")); len(v) != 3 {
		t.Errorf("%d of 3 versions found", len(v))
	}
	if v := must(r.Versions(ctx, "/REPORT.TXT")); len(v) != 3 {
		t.Errorf("%d of 3 versions found", len(v))
	}
	// Where both exist, each is itself.
	plant(t, r, "windows", func(s *saver) crypto.ID {
		return must(s.saveTree([]*node{{Name: "Report.txt", Type: TypeFile}, {Name: "report.txt", Type: TypeDir, Subtree: must(s.saveTree(nil))}}))
	})
	if v := must(r.Versions(ctx, "/Report.txt")); v[0].Entry.Type != TypeFile {
		t.Error("took one name for the other")
	}
}

func TestChangeOfMind(t *testing.T) {
	src, first := "", (*Snapshot)(nil)
	want := ""
	setup := func(m *storage.Mem) *Repo {
		src = sampleTree(t)
		r := testRepo(t, m)
		first = backup(t, r, src)
		want = restored(t, r, first.ID, src)
		os.Remove(filepath.Join(src, "big.bin"))
		os.Remove(filepath.Join(src, "copy of big.bin"))
		write(t, filepath.Join(src, "hello.txt"), []byte("other words"))
		backup(t, r, src)
		return r
	}
	n := crash(t, setup,
		func(r *Repo) error {
			if err := r.RemoveSnapshots(ctx, []string{first.ID}); err != nil {
				return err
			}
			if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
				return err
			}
			r.now = at(6 * days)
			return r.RestoreRemoved(ctx, []string{first.ID})
		},
		func(t *testing.T, m *storage.Mem) {
			r := reopen(t, m)
			r.now = at(6 * days)
			if gone := must(r.RemovedSnapshots(ctx, 0)); len(gone) == 1 {
				if gone[0].Snapshot.ID != first.ID {
					t.Fatalf("%+v", gone)
				}
				if err := r.RestoreRemoved(ctx, []string{first.ID}); err != nil {
					t.Fatal(err)
				}
			} else if len(gone) > 1 {
				t.Fatalf("%d deleted backups", len(gone))
			}
			for _, d := range []time.Duration{6, 20, 60} { // it stays, whatever the policy says
				r.now = at(d * days)
				must(r.Forget(ctx, Policy{Last: 1}, ForgetOptions{}))
				must(r.Prune(ctx, PruneOptions{}))
			}
			if n := len(must(r.Snapshots(ctx))); n != 2 {
				// The crash came before the removal, so it was never pinned.
				if s := must(r.Snapshots(ctx)); n != 1 || s[0].ID == first.ID {
					t.Fatalf("%d backups left", n)
				}
			} else {
				sameTree(t, want, restored(t, r, first.ID, src))
			}
			mustCheck(t, reopen(t, m))
			if n := objects(t, m, "removed/"); n > 2 { // one from day 60, and one for all before
				t.Errorf("%d records of removals never go away", n)
			}
		})
	t.Logf("survived a crash at each of %d writes", n)

	m := storage.NewMem()
	r := setup(m)
	if err := r.RemoveSnapshots(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	must(r.Prune(ctx, PruneOptions{}))
	r.now = at(8 * days)
	if len(must(r.RemovedSnapshots(ctx, 0))) != 0 {
		t.Error("offers what may be gone any moment")
	}
	if err := r.RestoreRemoved(ctx, []string{first.ID}); err != nil {
		t.Errorf("nothing has been deleted yet, but: %v", err)
	}
	if err := r.RemoveSnapshots(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	must(r.Prune(ctx, PruneOptions{}))
	r.now = at(16 * days)
	must(r.Prune(ctx, PruneOptions{}))
	if err := r.RestoreRemoved(ctx, []string{first.ID}); err == nil {
		t.Error("brought back a backup without its data")
	}
	mustCheck(t, reopen(t, m))
}

// Something else than Stowaway deletes backups at the provider.
func TestVanishedSnapshots(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	var seen []Vanished
	r.onVanish = func(v Vanished) { seen = append(seen, v) }
	first := backup(t, r, src)
	want := restored(t, r, first.ID, src)
	write(t, filepath.Join(src, "hello.txt"), []byte("other words"))
	second := backup(t, r, src)
	must(r.Snapshots(ctx))

	m.Delete(ctx, "snapshots/"+first.ID)
	if n := len(must(r.Snapshots(ctx))); n != 2 || len(seen) != 1 || seen[0] != (Vanished{1, 1}) {
		t.Fatalf("%d backups, told %+v", n, seen)
	}
	sameTree(t, want, restored(t, reopen(t, m), first.ID, src))

	// Another computer removes one properly.
	if err := reopen(t, m).RemoveSnapshots(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	if n := len(must(r.Snapshots(ctx))); n != 1 || len(seen) != 1 {
		t.Fatalf("%d backups, told %+v", n, seen)
	}

	// This time the data goes as well.
	third := backup(t, r, src)
	must(r.Snapshots(ctx))
	m.Delete(ctx, "snapshots/"+second.ID)
	for _, k := range dataKeys(t, m) {
		m.Delete(ctx, k)
	}
	if s := must(r.Snapshots(ctx)); len(s) != 1 || s[0].ID != third.ID || len(seen) != 2 || seen[1] != (Vanished{1, 0}) {
		t.Fatalf("%d backups, told %+v", len(s), seen)
	}
	must(r.Snapshots(ctx))
	if len(seen) != 2 {
		t.Error("complains again and again")
	}

	// A copy that lags behind is no reason to worry.
	copied := storage.NewMem()
	r2 := testRepo(t, copied)
	backup(t, r2, src)
	late := backup(t, r2, src)
	must(r2.Snapshots(ctx))
	copied.Delete(ctx, "snapshots/"+late.ID)
	ro := must(Open(ctx, copied, OpenOptions{Unlock: Unlock{Passphrase: pass}, CacheDir: r2.cache.root, ReadOnly: true,
		OnVanish: func(Vanished) { t.Error("complains about a copy") }}))
	if len(must(ro.Snapshots(ctx))) != 1 || !slices.Contains(r2.cache.names("snapshots"), late.ID) {
		t.Error("reading a copy changed the cache of the backup")
	}
}

// Backups and their data vanished here, but a second copy has them.
func TestAdopt(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	first := backup(t, r, src)
	want := restored(t, r, first.ID, src)
	mustCheck(t, r)
	other := storage.NewMem()
	copyOver := func() {
		m.List(ctx, "", func(i storage.Info) error {
			return other.Put(ctx, i.Key, must(m.Get(ctx, i.Key, 0, -1)))
		})
	}
	copyOver()
	os.RemoveAll(filepath.Join(src, "docs"))
	write(t, filepath.Join(src, "hello.txt"), []byte("other words"))
	second := backup(t, r, src)
	third := backup(t, r, src)
	copyOver()
	if err := r.RemoveSnapshots(ctx, []string{second.ID}); err != nil {
		t.Fatal(err)
	}
	m.Delete(ctx, "snapshots/"+first.ID)
	r2 := reopen(t, m) // knows nothing of the first one
	must(r2.Prune(ctx, PruneOptions{}))
	r2.now = at(8 * days)
	must(r2.Prune(ctx, PruneOptions{}))
	r2.now = at(80 * days)
	for range 3 {
		must(r2.Prune(ctx, PruneOptions{}))
	}
	if n := objects(t, m, "removed/"); n != 1 {
		t.Errorf("%d records", n)
	}
	lost := must(r2.Unexplained(ctx, []string{first.ID, second.ID}))
	if !slices.Equal(lost, []string{first.ID}) {
		t.Fatal(lost)
	}
	if err := r2.Adopt(ctx, other, lost, nil); err != nil {
		t.Fatal(err)
	}
	sameTree(t, want, restored(t, reopen(t, m), first.ID, src))
	must(r2.Prune(ctx, PruneOptions{}))
	r2.now = at(100 * days)
	must(r2.Prune(ctx, PruneOptions{}))
	mustCheck(t, reopen(t, m))
	sameTree(t, want, restored(t, reopen(t, m), first.ID, src))
	if s := must(r2.Snapshots(ctx)); len(s) != 2 || s[0].ID != third.ID {
		t.Error(len(s))
	}

	// Without all its data it must not come back.
	m.Delete(ctx, "snapshots/"+first.ID)
	for _, mem := range []*storage.Mem{m, other} {
		for _, k := range dataKeys(t, mem) {
			mem.Delete(ctx, k)
		}
	}
	if err := reopen(t, m).Adopt(ctx, other, lost, nil); err == nil {
		t.Error("brought back a backup without its data")
	}
	if err := r2.LetGo(ctx, lost); err != nil || len(must(r2.Unexplained(ctx, lost))) != 0 {
		t.Error("cannot let go", err)
	}
}

func TestClocksDisagree(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := pruneScene(t, m, src)
	r.storageTime = time.Now
	must(r.Prune(ctx, PruneOptions{}))
	n := objects(t, m, "data/")
	r.now = at(400 * days) // of this computer only
	if _, err := r.Prune(ctx, PruneOptions{}); err == nil || objects(t, m, "data/") != n {
		t.Errorf("deleted for good what was put in the trash today: %v", err)
	}
	if _, err := r.Forget(ctx, Policy{Within: 30 * days}, ForgetOptions{}); err == nil {
		t.Error("thinned out the history by a wrong clock")
	}
	if s := backup(t, r, src); time.Since(s.Time) > time.Hour || time.Until(s.Time) > time.Hour {
		t.Errorf("the backup is dated %v", s.Time)
	}
	now := time.Now()
	for _, c := range []struct{ ours, theirs, newest, want time.Duration }{
		{0, 0, -days, 0},
		{0, time.Minute, -days, 0},
		{0, -9000 * days, -days, 0}, // the storage has a dead battery
		{0, 9000 * days, -days, 0},
		{-9000 * days, 0, -days, 0}, // we have
		{9000 * days, 0, -days, 0},
		{0, 0, 9000 * days, 0},
	} {
		r.now = func() time.Time { return now.Add(c.ours) }
		r.skew.Store(int64(c.theirs - c.ours))
		if got := r.backupTime(now.Add(c.newest)).Sub(now); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// What the alarm goes by: per folder, for people's own files, and correctly for a
// folder that cannot be read today.
func TestCountsForTheAlarm(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	a, b := t.TempDir(), t.TempDir()
	for _, n := range []string{"1.jpg", "2.jpg", "sub/3.docx", "4.dll", "sub/5.dll"} {
		write(t, filepath.Join(a, filepath.FromSlash(n)), []byte(n))
	}
	write(t, filepath.Join(b, "6.jpg"), []byte("6"))
	s := backup(t, r, a, b)
	if s.Stats.Personal != 4 || s.Stats.PersonalNew != 4 || len(s.Stats.Sources) != 2 {
		t.Errorf("%+v", s.Stats)
	}
	write(t, filepath.Join(a, "1.jpg"), []byte("encrypted"))
	os.RemoveAll(b)
	s = must(r.Backup(ctx, BackupOptions{Sources: []string{a, b}, NoDefaultExcludes: true, Host: "test"}))
	if s.Stats.Personal != 4 || s.Stats.PersonalChanged != 1 || s.Stats.Files != 6 {
		t.Errorf("a missing folder is not counted as it was: %+v", s.Stats)
	}
	for _, src := range s.Stats.Sources {
		if want := map[string]SourceStat{a: {a, 5, 0, 1}, b: {b, 1, 0, 0}}[src.Path]; src != want {
			t.Errorf("%+v, want %+v", src, want)
		}
	}
}

// A process that runs for long must notice that a snapshot vanished even if
// another computer had deleted it and brought it back in the meantime.
func TestVanishedAfterChangeOfMind(t *testing.T) {
	m := storage.NewMem()
	testRepo(t, m)
	dirs := [2]string{t.TempDir(), t.TempDir()}
	open := func(i int) *Repo {
		return must(Open(ctx, m, OpenOptions{Unlock: Unlock{Passphrase: pass}, CacheDir: dirs[i]}))
	}
	a, b := open(0), open(1)
	root := plantTree(t, "x.txt")
	o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}
	first := must(a.Backup(ctx, o))
	must(a.Backup(ctx, o))
	look := func(want int) {
		t.Helper()
		if n := len(must(b.Snapshots(ctx))); n != want {
			t.Fatalf("%d snapshots, want %d", n, want)
		}
	}
	look(2)
	if err := a.RemoveSnapshots(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	look(1)
	if err := a.RestoreRemoved(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	look(2)
	if err := m.Delete(ctx, "snapshots/"+first.ID); err != nil {
		t.Fatal(err)
	}
	b = open(1)
	look(2)
}

// A backup is deleted, its data goes to the trash, and it is brought back. The
// next backup builds on it before a prune took the data out of the trash again.
func TestBackupAfterChangeOfMind(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	root := plantTree(t, "same.txt")
	mail := filepath.Join(root, "mail.pst")
	o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}
	must(r.Backup(ctx, o))
	write(t, mail, []byte("version 1"))
	write(t, filepath.Join(root, "big.bin"), random(3<<20, 7))
	r.now, r.storageTime = at(5*time.Hour), at(5*time.Hour) // files as new as the backup are always read again
	newest := must(r.Backup(ctx, o))
	if err := r.RemoveSnapshots(ctx, []string{newest.ID}); err != nil {
		t.Fatal(err)
	}
	if res := must(r.Prune(ctx, PruneOptions{})); res.TrashedPacks == 0 {
		t.Fatalf("%+v", res)
	}
	if err := r.RestoreRemoved(ctx, []string{newest.ID}); err != nil {
		t.Fatal(err)
	}

	write(t, mail, []byte("version 2, which nobody can read"))
	free := locked(t, mail)
	s := must(r.Backup(ctx, o))
	free()
	if got := content(t, r, "latest", mail); got != "version 1" {
		t.Errorf("the backup holds %q", got)
	}
	if s.Stats.BytesUploaded > 1<<20 {
		t.Errorf("%d bytes were sent again", s.Stats.BytesUploaded)
	}
	mustCheck(t, r)

	// From now on the data is needed by a backup of its own, for good.
	if err := r.Pin(ctx, newest.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveSnapshots(ctx, []string{newest.ID}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{30 * 24 * time.Hour, 60 * 24 * time.Hour, 90 * 24 * time.Hour} {
		r.now, r.storageTime = at(d), at(d)
		must(r.Prune(ctx, PruneOptions{}))
	}
	if got := content(t, r, "latest", mail); got != "version 1" {
		t.Errorf("after some prunes the backup holds %q", got)
	}
	mustCheck(t, r)

	// If the data in the trash is really gone, nothing may rely on it.
	write(t, mail, []byte("version 3"))
	s = must(r.Backup(ctx, o))
	if err := r.RemoveSnapshots(ctx, []string{s.ID}); err != nil {
		t.Fatal(err)
	}
	must(r.Prune(ctx, PruneOptions{}))
	if err := r.RestoreRemoved(ctx, []string{s.ID}); err != nil {
		t.Fatal(err)
	}
	idx := must(r.loadIndex(ctx, true))
	for _, p := range idx.all() {
		if p.trashed > 0 {
			if err := m.Delete(ctx, packKey(p.id)); err != nil {
				t.Fatal(err)
			}
		}
	}
	must(r.Backup(ctx, o))
	if got := content(t, r, "latest", mail); got != "version 3" {
		t.Errorf("the backup holds %q", got)
	}
}
