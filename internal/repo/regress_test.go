package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// ---- helpers ----

func snapFile(t *testing.T, r *Repo, snap, native string) ([]byte, error) {
	t.Helper()
	p, err := SnapshotPath(native)
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := r.OpenFile(ctx, snap, p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// linkDir makes link stand for the directory target: a junction on Windows
// (which needs no privilege), a symlink elsewhere.
func linkDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
}

// plant writes a snapshot whose tree is given directly.
func plant(t *testing.T, r *Repo, osName string, build func(s *saver) crypto.ID) string {
	t.Helper()
	idx, err := r.loadIndex(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	s := r.newSaver(ctx, idx, 0, false, false)
	id := build(s)
	if err := s.finish(); err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(&Snapshot{Time: time.Now(), Host: "h", OS: osName, Sources: []string{"/x"}, Tree: id})
	name, err := r.putMeta(ctx, "snapshot", "snapshots", js)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// ---- backup ----

// entryFromInfo masks the DIRECTORY attribute before testing it, so a junction or mounted volume
// chosen as a source is TypeOther: nothing in it is stored, and the backup counts as complete.
func TestReviewJunctionAsSource(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	base := t.TempDir()
	real, link := filepath.Join(base, "real"), filepath.Join(base, "Photos")
	write(t, filepath.Join(real, "wedding.jpg"), []byte("irreplaceable"))
	linkDir(t, real, link)
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{link}, Host: "test"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := snapFile(t, r, s.ID, filepath.Join(link, "wedding.jpg"))
	if (err != nil || string(b) != "irreplaceable") && !s.Partial() {
		t.Errorf("backup reported success but holds nothing of the folder: %v, stats %+v", err, s.Stats)
	}
}

// A chosen link whose target is gone is stored as a link (or "other") without any error.
func TestReviewLinkedSourceDisconnected(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	base := t.TempDir()
	real, link, other := filepath.Join(base, "real"), filepath.Join(base, "Photos"), filepath.Join(base, "other")
	write(t, filepath.Join(real, "wedding.jpg"), []byte("irreplaceable"))
	write(t, filepath.Join(other, "x"), []byte("x"))
	linkDir(t, real, link)
	os.RemoveAll(real)
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{link, other}, Host: "test"})
	if err == nil && !s.Partial() {
		t.Error("the target of a chosen, linked folder is gone and the backup reports complete success")
	}
}

// Every "does not exist" below a source counts as a deletion, also when the whole source is gone.
func TestReviewUnpluggedMidBackup(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	base := t.TempDir()
	real, link := filepath.Join(base, "real"), filepath.Join(base, "drive")
	for i := range 200 {
		write(t, filepath.Join(real, "data", fmt.Sprintf("d%02d", i%10), fmt.Sprintf("f%03d", i)), random(20_000, uint64(i)))
	}
	linkDir(t, real, link)
	src := filepath.Join(link, "data")
	s1 := backup(t, r, src)
	for i := range 200 { // so that everything is read again
		write(t, filepath.Join(real, "data", fmt.Sprintf("d%02d", i%10), fmt.Sprintf("f%03d", i)), random(20_001, uint64(1000+i)))
	}
	var once atomic.Bool
	m.SetHook(func(op, key string) error {
		if op == "put" && strings.HasPrefix(key, "data/") && once.CompareAndSwap(false, true) {
			return os.Remove(link) // the USB plug
		}
		return nil
	})
	s2, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "test", NoDefaultExcludes: true, Readers: 1, Uploads: 1})
	m.SetHook(nil)
	if err != nil {
		t.Skip("reported:", err)
	}
	if !s2.Partial() {
		t.Errorf("the drive vanished during the backup: %d of %d files left, and the snapshot counts as complete", s2.Stats.Files, s1.Stats.Files)
	}
}

// NTFS updates the directory's copy of size and times only when a writer closes the file or flushes it.
// readDir uses that copy, so files that stay open look unchanged for as long as they stay open.
func TestReviewFileHeldOpen(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	p := filepath.Join(src, "app.db")
	write(t, p, bytes.Repeat([]byte("old "), 1000))
	f, err := os.OpenFile(p, os.O_RDWR, 0) // a database, virtual disk, or mail store in use
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	backup(t, r, src)
	for round := range 3 {
		time.Sleep(50 * time.Millisecond)
		want := bytes.Repeat([]byte(fmt.Sprintf("new%d", round)), 2000+round)
		if _, err := f.WriteAt(want, 0); err != nil {
			t.Fatal(err)
		}
		s := backup(t, r, src)
		if got, err := snapFile(t, r, s.ID, p); err != nil || !bytes.Equal(got, want) {
			t.Errorf("round %d: a complete backup holds an old version (%d bytes %.8q, want %d bytes): %v", round, len(got), got, len(want), err)
		}
	}
}

// NTFS updates only the directory entry of the hard link that was used for writing.
func TestReviewHardLink(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	base := t.TempDir()
	a, src := filepath.Join(base, "a"), filepath.Join(base, "src")
	write(t, filepath.Join(a, "x"), []byte("old"))
	os.MkdirAll(src, 0o755)
	if err := os.Link(filepath.Join(a, "x"), filepath.Join(src, "y")); err != nil {
		t.Skip(err)
	}
	backup(t, r, src)
	time.Sleep(50 * time.Millisecond)
	f, err := os.OpenFile(filepath.Join(a, "x"), os.O_RDWR|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("new and longer")
	f.Close()
	s := backup(t, r, src)
	if got, err := snapFile(t, r, s.ID, filepath.Join(src, "y")); err != nil || string(got) != "new and longer" {
		t.Errorf("a complete backup holds the old version %q %v", got, err)
	}
}

// A file chosen as a source goes through os.Lstat, which has no change time on Windows (see TestSneakyEdit).
func TestReviewSneakyEditOfFileSource(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	f := filepath.Join(t.TempDir(), "container.hc")
	write(t, f, []byte("aaaa"))
	fi, _ := os.Stat(f)
	backup(t, r, f)
	time.Sleep(20 * time.Millisecond)
	write(t, f, []byte("bbbb"))
	if err := os.Chtimes(f, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	s := backup(t, r, f)
	if got, err := snapFile(t, r, s.ID, f); err != nil || string(got) != "bbbb" {
		t.Errorf("the edit was missed: %q %v", got, err)
	}
}

// planSources puts "/" on the root of the virtual tree, whose native path Backup never looks at.
func TestReviewUnixRootSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix only")
	}
	r := testRepo(t, storage.NewMem())
	src, err := filepath.EvalSymlinks(t.TempDir()) // on macOS /var is a link to /private/var
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "f"), []byte("x"))
	var ex []string // everything but src
	for dir := src; dir != "/"; dir = filepath.Dir(dir) {
		des, err := os.ReadDir(filepath.Dir(dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range des {
			if p := filepath.Join(filepath.Dir(dir), d.Name()); p != dir {
				ex = append(ex, p)
			}
		}
	}
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{"/"}, Host: "test", NoDefaultExcludes: true, Excludes: ex})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapFile(t, r, s.ID, filepath.Join(src, "f")); err != nil && !s.Partial() {
		t.Errorf("backing up / stored nothing and reported success: %v %+v", err, s.Stats)
	}
}

// lstatDir treats every error as "vanished", also permission and I/O errors.
func TestReviewUnixLstatFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("Unix only, not as root")
	}
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	write(t, filepath.Join(src, "d", "f"), []byte("x"))
	write(t, filepath.Join(src, "g"), []byte("x"))
	os.Chmod(filepath.Join(src, "d"), 0o444) // may be listed, not entered
	defer os.Chmod(filepath.Join(src, "d"), 0o755)
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "test", NoDefaultExcludes: true})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Partial() {
		t.Errorf("a file that cannot be examined was left out without a word: %+v", s.Stats)
	}
}

// A changed file that is now online-only is dropped instead of keeping the version we have as stale.
func TestReviewCloudFileDropsOut(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	f := filepath.Join(src, "thesis.docx")
	write(t, f, []byte("version 1"))
	backup(t, r, src)
	write(t, f, []byte("version two"))
	if out, err := exec.Command("attrib", "+O", f).CombinedOutput(); err != nil {
		t.Skip(err, string(out))
	}
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "test", NoDefaultExcludes: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := snapFile(t, r, s.ID, f); err != nil && !s.Partial() {
		t.Errorf("a file we already had dropped out of a complete backup: %q %v %+v", got, err, s.Stats)
	}
}

// On cancel or upload failure, directory goroutines still run when finish closes saver.packs.
// Needs a child process, since a panic in a goroutine cannot be recovered.
func TestReviewCancelCrashesProcess(t *testing.T) {
	if os.Getenv("REVIEW_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReviewCancelCrashesProcess$", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), "REVIEW_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			i := max(0, bytes.Index(out, []byte("panic:")))
			t.Errorf("cancelling a backup killed the whole process: %v\n%s", err, out[i:min(len(out), i+900)])
		}
		return
	}
	src := t.TempDir()
	for i := range 3000 {
		write(t, filepath.Join(src, fmt.Sprintf("d%d", i/600), fmt.Sprintf("f%04d", i)), random(300, uint64(i)))
	}
	for round := range 40 {
		m := storage.NewMem()
		r := testRepo(t, m)
		c, cancel := context.WithCancel(ctx)
		var puts atomic.Int64
		m.SetHook(func(op, key string) error {
			if op == "put" && strings.HasPrefix(key, "data/") && puts.Add(1) == int64(1+round%16) {
				cancel()
			}
			return nil
		})
		r.Backup(c, BackupOptions{Sources: []string{src}, NoDefaultExcludes: true})
		time.Sleep(20 * time.Millisecond)
	}
}

// ---- prune ----

// Packs that no index mentions are trashed as leftovers even if snapshots miss content (lost > 0).
func TestReviewLostIndexObjectThenPrune(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := t.TempDir()
	write(t, filepath.Join(src, "big"), random(6_000_000, 3))
	backup(t, r, src)
	os.Remove(filepath.Join(src, "big")) // from now on the repository has the only copy
	write(t, filepath.Join(src, "small"), []byte("x"))
	backup(t, r, src)

	idx := must(r.loadIndex(ctx, true))
	lost := ""
	var packs []crypto.ID
	for name, ids := range r.idxFiles {
		onlyData := true
		for _, id := range ids {
			onlyData = onlyData && idx.packs[id].kind == crypto.Data
		}
		if onlyData {
			lost, packs = name, ids
		}
	}
	if lost == "" {
		t.Fatal("the scenario is broken")
	}
	m.Delete(ctx, "index/"+lost) // one lost object out of many; every pack is intact
	r = reopen(t, m)
	for _, days := range []int{0, 8} {
		r.now = func() time.Time { return time.Now().Add(time.Duration(days) * 24 * time.Hour) }
		if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
			t.Skip("refused:", err)
		}
	}
	gone := 0
	for _, id := range packs {
		if _, err := m.Stat(ctx, packKey(id)); err != nil {
			gone++
		}
	}
	if gone > 0 {
		t.Errorf("prune permanently deleted %d intact packs that a snapshot needs", gone)
	}
}

// The first prune trashes unindexed packs without their blob lists. The second one removes them from the
// index object that arrived since, and with it the only record of what they hold.
func TestReviewPruneTwiceDuringBackup(t *testing.T) {
	m := storage.NewMem()
	a := testRepo(t, m)
	first := filepath.Join(t.TempDir(), "first")
	write(t, filepath.Join(first, "a"), random(50_000, 9))
	backup(t, a, first)
	src := t.TempDir()
	write(t, filepath.Join(src, "f"), random(100_000, 10))

	extra := t.TempDir()
	write(t, filepath.Join(extra, "z"), random(1000, 77))
	old := backup(t, a, extra)
	b := reopen(t, m)
	var busy, one, two atomic.Bool
	prune := func() {
		busy.Store(true)
		defer busy.Store(false)
		// b's lock expired, but b does not notice.
		locks := map[string][]byte{}
		m.List(ctx, "locks/", func(i storage.Info) error {
			locks[i.Key] = must(m.Get(ctx, i.Key, 0, -1))
			return m.Delete(ctx, i.Key)
		})
		defer func() {
			for k, v := range locks {
				m.Put(ctx, k, v)
			}
		}()
		if _, err := a.Prune(ctx, PruneOptions{}); err != nil {
			t.Error(err)
		}
	}
	m.SetHook(func(op, key string) error {
		if busy.Load() || op != "put" {
			return nil
		}
		if strings.HasPrefix(key, "index/") && one.CompareAndSwap(false, true) {
			prune() // sees b's packs, but not yet their index
		}
		if strings.HasPrefix(key, "snapshots/") && two.CompareAndSwap(false, true) {
			busy.Store(true)
			if err := a.RemoveSnapshots(ctx, []string{old.ID}); err != nil { // something else to clean up
				t.Error(err)
			}
			prune() // the next day
		}
		return nil
	})
	s := backup(t, b, src)
	m.SetHook(nil)
	res, err := reopen(t, m).Restore(ctx, RestoreOptions{SnapshotID: s.ID, Target: t.TempDir()})
	if err != nil || len(res.Errors) > 0 {
		t.Errorf("a snapshot made minutes ago cannot be read although nothing was deleted yet: %v", err)
	}
}

// ---- check ----

// Quarantined packs have trashed != 0. Check then neither reads them nor counts them as bad.
func TestReviewSecondCheckSaysHealthy(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := t.TempDir()
	write(t, filepath.Join(src, "f"), random(40_000, 5))
	backup(t, r, src)
	idx := must(r.loadIndex(ctx, true))
	for _, p := range idx.all() {
		if p.kind == crypto.Data {
			m.Mutate(packKey(p.id), func(b []byte) []byte { b[30] ^= 1; return b })
		}
	}
	if res := must(r.Check(ctx, CheckOptions{ReadData: true})); res.OK() {
		t.Fatal("the scenario is broken")
	}
	res := must(r.Check(ctx, CheckOptions{ReadData: true}))
	rr := must(r.Restore(ctx, RestoreOptions{Target: t.TempDir()}))
	if res.OK() && len(rr.Errors) > 0 {
		t.Errorf("a full check calls the backup healthy, but restoring fails: %+v", rr.Errors)
	}
}

// Tree packs are read from the local cache, so damage at the provider stays invisible.
func TestReviewCheckTrustsCachedListings(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	backup(t, r, sampleTree(t))
	for _, p := range must(r.loadIndex(ctx, true)).all() {
		if p.kind == crypto.Tree {
			m.Mutate(packKey(p.id), func(b []byte) []byte { b[30] ^= 1; b[len(b)/2] ^= 1; return b })
		}
	}
	res := must(r.Check(ctx, CheckOptions{}))
	rr, err := reopen(t, m).Restore(ctx, RestoreOptions{Target: t.TempDir()})
	if res.OK() && (err != nil || len(rr.Errors) > 0) {
		t.Errorf("check found every folder readable, but only in the local cache: %v %+v", err, rr)
	}
}

// Slot.Describe only proves that the label is intact, not the wrapped master key.
func TestReviewCheckIgnoresDamagedKeys(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	backup(t, r, sampleTree(t))
	m.List(ctx, "keys/", func(i storage.Info) error {
		m.Mutate(i.Key, func(b []byte) []byte {
			var s crypto.Slot
			json.Unmarshal(b, &s)
			s.Wrapped[30] ^= 1
			return must(json.Marshal(s))
		})
		return nil
	})
	res := must(r.Check(ctx, CheckOptions{ReadData: true}))
	if _, err := Open(ctx, m, OpenOptions{Unlock: Unlock{Passphrase: pass}}); err != nil && res.OK() {
		t.Errorf("every key slot is damaged and check says all is well: %v", err)
	}
}

// A snapshot that is listed but cannot be fetched counts as "removed since the listing" for ever.
func TestReviewListedSnapshotCannotBeRead(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := t.TempDir()
	write(t, filepath.Join(src, "f"), []byte("old"))
	backup(t, r, src)
	write(t, filepath.Join(src, "f"), []byte("newer"))
	s2 := backup(t, r, src)
	m.SetHook(func(op, key string) error { // the provider lists it, but has lost it
		if op == "get" && key == "snapshots/"+s2.ID {
			return storage.ErrNotExist
		}
		return nil
	})
	r = reopen(t, m)
	res := must(r.Check(ctx, CheckOptions{ReadData: true}))
	got, err := snapFile(t, r, "latest", filepath.Join(src, "f"))
	if res.OK() {
		t.Errorf("check is silent about a lost snapshot, and \"latest\" quietly yields %q (%v)", got, err)
	}
}

// Check loads the index before it lists the snapshots.
func TestReviewCheckDuringBackup(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	backup(t, r, src)
	other := t.TempDir()
	write(t, filepath.Join(other, "x"), []byte("other"))
	c, b := reopen(t, m), reopen(t, m)
	var once atomic.Bool
	m.SetHook(func(op, key string) error {
		if op == "list" && key == "snapshots/" && once.CompareAndSwap(false, true) {
			backup(t, b, other) // another computer finishes right now
		}
		return nil
	})
	if res := must(c.Check(ctx, CheckOptions{})); !res.OK() {
		t.Errorf("a healthy backup was called damaged: %v", res.Problems)
	}
}

// ---- restore ----

// Two snapshot files with one destination: the second replaces the first, and both are counted.
func TestReviewCaseCollision(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("needs a case-insensitive file system")
	}
	r := testRepo(t, storage.NewMem())
	id := plant(t, r, "linux", func(s *saver) crypto.ID {
		var ns []*node
		for _, n := range []string{"README", "readme"} {
			c := must(s.save(crypto.Data, []byte("contents of "+n)))
			ns = append(ns, &node{Name: n, Type: TypeFile, Size: int64(len("contents of ") + len(n)), Content: []crypto.ID{c}})
		}
		return must(s.saveTree(ns))
	})
	for _, mode := range []string{OverwriteAlways, OverwriteNever} {
		for range 40 { // files are finished in parallel, so the outcome varies
			target := t.TempDir()
			res := must(r.Restore(ctx, RestoreOptions{SnapshotID: id, Target: target, Overwrite: mode}))
			des, _ := os.ReadDir(target)
			if len(res.Errors) == 0 && int(res.Files) != len(des) {
				t.Errorf("overwrite %s: claims %d files restored without errors, but %d exist", mode, res.Files, len(des))
				break
			}
		}
	}
}

// link removes what is there before it knows that it can create the link. On Windows it usually cannot.
func TestReviewLinkRemovesFile(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	target := t.TempDir()
	link := "elsewhere"
	if os.Symlink(link, filepath.Join(target, "probe")) == nil { // this account may create links, so make it fail otherwise
		os.Remove(filepath.Join(target, "probe"))
		link = "bad\x00target"
	}
	id := plant(t, r, "linux", func(s *saver) crypto.ID {
		return must(s.saveTree([]*node{{Name: "notes", Type: TypeSymlink, Target: link}}))
	})
	write(t, filepath.Join(target, "notes"), []byte("my own work"))
	res := must(r.Restore(ctx, RestoreOptions{SnapshotID: id, Target: target, Overwrite: OverwriteChanged}))
	if b, err := os.ReadFile(filepath.Join(target, "notes")); len(res.Errors) > 0 && string(b) != "my own work" {
		t.Errorf("the link could not be created (%v), and the file in its place was deleted anyway: %v", res.Errors, err)
	}
}

// index.live holds one location per blob, so an intact second copy is neither tried nor counted by prune.
func TestReviewSecondCopyNotTried(t *testing.T) {
	m := storage.NewMem()
	a := testRepo(t, m)
	b := reopen(t, m)
	src := t.TempDir()
	write(t, filepath.Join(src, "f"), random(40_000, 5))
	var once atomic.Bool
	m.SetHook(func(op, key string) error { // two computers store the same file at the same time
		if op == "put" && strings.HasPrefix(key, "index/") && once.CompareAndSwap(false, true) {
			backup(t, b, src)
		}
		return nil
	})
	backup(t, a, src)
	m.SetHook(nil)
	r := reopen(t, m)
	idx := must(r.loadIndex(ctx, true))
	for _, ref := range idx.refs {
		if ref.pack.kind == crypto.Data {
			m.Delete(ctx, packKey(ref.pack.id)) // the copy that the index happens to prefer
		}
	}
	res := must(r.Restore(ctx, RestoreOptions{Target: t.TempDir()}))
	if len(res.Errors) > 0 {
		t.Errorf("restore failed although an intact, indexed copy exists: %v", res.Errors)
	}
}

// Restore uses the index in memory, although another computer repacked and deleted what it points to.
func TestReviewStaleIndexRestore(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := pruneScene(t, m, src)
	long := reopen(t, m) // a process that stays open
	must(long.List(ctx, "latest", "/"))
	for _, days := range []int{0, 30} {
		r.now = func() time.Time { return time.Now().Add(time.Duration(days) * 24 * time.Hour) }
		must(r.Prune(ctx, PruneOptions{}))
	}
	res, err := long.Restore(ctx, RestoreOptions{Target: t.TempDir()})
	if err != nil || len(res.Errors) > 0 {
		t.Errorf("a healthy backup cannot be restored by a process that stayed open: %v %d errors", err, len(res.Errors))
	}
}

// "/UNC/server" is not recognised as a virtual level.
func TestReviewNetworkShareInPlace(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	r := testRepo(t, storage.NewMem())
	id := plant(t, r, "windows", func(s *saver) crypto.ID {
		c := must(s.save(crypto.Data, []byte("x")))
		sub := must(s.saveTree([]*node{{Name: "f", Type: TypeFile, Size: 1, Content: []crypto.ID{c}}}))
		for _, n := range []string{"share", "nas.invalid", "UNC"} {
			sub = must(s.saveTree([]*node{{Name: n, Type: TypeDir, Subtree: sub}}))
		}
		return sub
	})
	res := must(r.Restore(ctx, RestoreOptions{SnapshotID: id, DryRun: true}))
	if res.Files != 1 {
		t.Errorf("nothing of a network share can be restored in place: %+v", res)
	}
}

// finish gives up on a complete, verified file if its owner or times cannot be set.
func TestReviewMetadataFailureDropsContent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() != 0 {
		t.Skip("needs a root that may not change owners, e.g. unshare -r, or a mounted FAT disk")
	}
	r := testRepo(t, storage.NewMem())
	target := t.TempDir()
	id := plant(t, r, "linux", func(s *saver) crypto.ID {
		c := must(s.save(crypto.Data, []byte("precious")))
		return must(s.saveTree([]*node{{Name: "f", Type: TypeFile, Size: 8, Mode: 0o644, UID: 12345, GID: 12345,
			Content: []crypto.ID{c}}}))
	})
	res := must(r.Restore(ctx, RestoreOptions{SnapshotID: id, Target: target}))
	if _, err := os.Stat(filepath.Join(target, "f")); err != nil {
		t.Errorf("verified content was thrown away because its metadata could not be set: %+v", res.Errors)
	}
}

// ---- keys ----

// Two computers set up the same destination at once. The config of the last one wins; the other never notices.
func TestReviewConcurrentInit(t *testing.T) {
	m := storage.NewMem()
	var once atomic.Bool
	var secondErr error
	m.SetHook(func(op, key string) error {
		if op == "put" && key == "config" && once.CompareAndSwap(false, true) {
			_, _, secondErr = initWith(ctx, m, InitOptions{Passphrase: "another passphrase 123", KDF: fastKDF}, smallConfig())
		}
		return nil
	})
	r, _, err := initWith(ctx, m, InitOptions{Passphrase: pass, KDF: fastKDF}, smallConfig())
	if err != nil {
		t.Fatal(err)
	}
	if secondErr == nil {
		t.Error("both setups believe they succeeded")
	}
	backup(t, r, sampleTree(t))
	reopen(t, m)
}

// A folder of the snapshot has since become a link to somewhere else.
func TestReviewRestoreThroughLink(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src, elsewhere := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "docs", "f"), []byte("from the backup"))
	backup(t, r, src)
	os.RemoveAll(filepath.Join(src, "docs"))
	write(t, filepath.Join(elsewhere, "f"), []byte("unrelated"))
	linkDir(t, elsewhere, filepath.Join(src, "docs"))
	must(r.Restore(ctx, RestoreOptions{Overwrite: OverwriteChanged}))
	if b, _ := os.ReadFile(filepath.Join(elsewhere, "f")); string(b) != "unrelated" {
		t.Error("restore replaced a file outside the restored folder, through a link")
	}
}

// Negative counts are neither rejected nor harmless.
func TestReviewNegativePolicy(t *testing.T) {
	var snaps []Snapshot
	for i := range 5 {
		snaps = append(snaps, Snapshot{ID: fmt.Sprint(i), Time: time.Now().Add(-time.Duration(i) * 24 * time.Hour)})
	}
	if res := applyPolicy(snaps, Policy{Daily: -1}, time.Now()); len(res.Remove) > 0 {
		t.Errorf("Daily: -1, which means \"unlimited\" in other tools, removes %d of 5 snapshots", len(res.Remove))
	}
}

// lookup takes the first of several names that look the same after JSON.
func TestReviewAmbiguousName(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	id := plant(t, r, "linux", func(s *saver) crypto.ID {
		var ns []*node
		for _, name := range []string{"a\xfe", "a\xff"} { // two names that look the same in JSON
			n := &node{Type: TypeFile, Size: 1, Content: []crypto.ID{must(s.save(crypto.Data, []byte(name[1:])))}}
			n.setName(name)
			ns = append(ns, n)
		}
		return must(s.saveTree(ns))
	})
	var shown []Entry
	json.Unmarshal(must(json.Marshal(must(r.List(ctx, id, "/")))), &shown) // what a user interface gets
	f, _, err := r.OpenFile(ctx, id, shown[1].Path)
	if err != nil {
		return // refusing is fine
	}
	if b := must(io.ReadAll(f)); string(b) != "\xff" {
		t.Errorf("opened the second file and got the contents of the first: %x", b)
	}
}
