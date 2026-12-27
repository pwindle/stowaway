package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

var (
	ctx     = context.Background()
	fastKDF = crypto.KDF{Name: "argon2id", Time: 1, MemoryKiB: 64, Threads: 1}
)

const pass = "correct horse battery staple"

// small packs and chunks make small tests exercise the interesting paths.
func smallConfig() repoConfig {
	return repoConfig{Version: formatVersion, ID: crypto.RandomHex(16), Created: time.Now(),
		PackSize: 64 << 10, Chunker: chunkParams{Min: 2 << 10, Avg: 8 << 10, Max: 32 << 10}}
}

func testRepo(t *testing.T, b storage.Backend) *Repo {
	t.Helper()
	r, _, err := initWith(ctx, b, InitOptions{Passphrase: pass, KDF: fastKDF, CacheDir: t.TempDir()}, smallConfig())
	if err != nil {
		t.Fatal(err)
	}
	r.onWarn = func(s string) { t.Log("warning:", s) }
	r.storageTime = func() time.Time { return r.now() }
	return r
}

// reopen opens the repository like another computer would: with an empty cache.
func reopen(t *testing.T, b storage.Backend) *Repo {
	t.Helper()
	r, err := Open(ctx, b, OpenOptions{Unlock: Unlock{Passphrase: pass}, CacheDir: t.TempDir(),
		OnWarning: func(s string) { t.Log("warning:", s) }})
	if err != nil {
		t.Fatal(err)
	}
	r.storageTime = func() time.Time { return r.now() }
	return r
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func random(n int, seed uint64) []byte {
	b := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, 1))
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

func sampleTree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	write(t, filepath.Join(dir, "empty.txt"), nil)
	write(t, filepath.Join(dir, "hello.txt"), []byte("hello world"))
	write(t, filepath.Join(dir, "big.bin"), random(700_000, 1))
	write(t, filepath.Join(dir, "copy of big.bin"), random(700_000, 1))
	write(t, filepath.Join(dir, "text.log"), bytes.Repeat([]byte("the same line again and again\n"), 20_000))
	write(t, filepath.Join(dir, "deep", "er", "and", "deeper", "ünïcödé 文件.txt"), []byte("unicode"))
	for i := range 40 {
		write(t, filepath.Join(dir, "many", fmt.Sprintf("f%03d", i)), random(500+i*37, uint64(100+i)))
	}
	if err := os.MkdirAll(filepath.Join(dir, "empty dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2001, 2, 3, 4, 5, 6, 789_000_000, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, "hello.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func backup(t *testing.T, r *Repo, dirs ...string) *Snapshot {
	t.Helper()
	s, err := r.Backup(ctx, BackupOptions{Sources: dirs, NoDefaultExcludes: true, Host: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Partial() {
		t.Fatalf("partial backup: %+v", s.Errors)
	}
	return s
}

// sameTree compares two directories: names, contents, and modification times.
func sameTree(t *testing.T, want, got string) {
	t.Helper()
	list := func(root string) map[string]string {
		m := map[string]string{}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			fi, err := d.Info()
			if err != nil {
				return err
			}
			desc := fmt.Sprint(fi.Mode().Type(), " ", fi.ModTime().UnixNano())
			if d.Type().IsRegular() {
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				desc += fmt.Sprintf(" %d %x", len(b), crypto.ID(NewTestSum(b)))
			}
			m[rel] = desc
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	a, b := list(want), list(got)
	for k, v := range a {
		if b[k] != v {
			t.Errorf("%s: want %q, got %q", k, v, b[k])
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			t.Errorf("unexpected %s", k)
		}
	}
}

func restored(t *testing.T, r *Repo, snap, src string) string {
	t.Helper()
	target := t.TempDir()
	res, err := r.Restore(ctx, RestoreOptions{SnapshotID: snap, Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("restore errors: %+v", res.Errors)
	}
	sp, err := SnapshotPath(src)
	if err != nil {
		t.Fatal(err)
	}
	p, err := restorePath(target, sp)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustCheck(t *testing.T, r *Repo) *CheckResult {
	t.Helper()
	res, err := r.Check(ctx, CheckOptions{ReadData: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK() {
		t.Fatalf("check found problems: %v (files %v)", res.Problems, res.DamagedFiles)
	}
	return res
}

func TestRoundTrip(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	s := backup(t, r, src)
	if s.Stats.Files != 46 || s.Stats.FilesNew != 46 {
		t.Errorf("stats: %+v", s.Stats)
	}
	if s.Stats.BytesNew > 700_000+650_000+200_000 {
		t.Errorf("identical files were not deduplicated: %d new bytes", s.Stats.BytesNew)
	}
	sameTree(t, src, restored(t, reopen(t, m), "latest", src))
	res := mustCheck(t, reopen(t, m))
	if res.Snapshots != 1 || res.Packs == 0 || res.PacksRead != res.Packs {
		t.Errorf("check: %+v", res)
	}
}

func TestNothingReadableReachesTheProvider(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := filepath.Join(t.TempDir(), "SECRETDIRNAME")
	write(t, filepath.Join(src, "SECRETFILENAME.txt"), []byte("SECRETCONTENT"))
	if _, _, err := r.AddDevice(ctx, "SECRETLABEL"); err != nil {
		t.Fatal(err)
	}
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "SECRETHOST", Tags: []string{"SECRETTAG"}})
	if err != nil {
		t.Fatal(err)
	}
	plainHash := NewTestSum([]byte("SECRETCONTENT"))
	n := 0
	err = m.List(ctx, "", func(i storage.Info) error {
		n++
		b, err := m.Get(ctx, i.Key, 0, -1)
		if err != nil {
			return err
		}
		for _, hay := range [][]byte{b, []byte(i.Key)} {
			if bytes.Contains(hay, []byte("SECRET")) || bytes.Contains(hay, plainHash[:]) || bytes.Contains(hay, []byte(s.Tree.String())) {
				t.Errorf("%s leaks something", i.Key)
			}
		}
		return nil
	})
	if err != nil || n < 6 {
		t.Fatal(n, err)
	}
}

func TestIncremental(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	s1 := backup(t, r, src)
	s2 := backup(t, r, src)
	if s2.Stats.FilesUnchanged != 46 || s2.Stats.BytesUploaded != 0 || s2.Tree != s1.Tree {
		t.Errorf("an unchanged tree must cost nothing: %+v", s2.Stats)
	}
	// Insert bytes near the start: only nearby chunks may change.
	big := random(700_000, 1)
	big = append(append(append([]byte{}, big[:1000]...), "inserted"...), big[1000:]...)
	write(t, filepath.Join(src, "big.bin"), big)
	os.Remove(filepath.Join(src, "hello.txt"))
	s3 := backup(t, r, src)
	if s3.Stats.FilesChanged != 1 || s3.Stats.FilesNew != 0 || s3.Stats.BytesNew > 100_000 {
		t.Errorf("a small insertion was expensive: %+v", s3.Stats)
	}
	sameTree(t, src, restored(t, r, s3.ID, src))
	d, err := r.Diff(ctx, s2.ID, s3.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range d {
		if e.Type == TypeFile {
			got[filepath.Base(e.Path)] = e.Change
		}
	}
	if len(got) != 2 || got["big.bin"] != "modified" || got["hello.txt"] != "removed" {
		t.Errorf("diff: %v", got)
	}
}

// An edit that keeps size and modification time must not be missed.
func TestSneakyEdit(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	f := filepath.Join(src, "container.hc")
	write(t, f, []byte("aaaa"))
	fi, _ := os.Stat(f)
	backup(t, r, src)
	time.Sleep(20 * time.Millisecond)
	write(t, f, []byte("bbbb"))
	if err := os.Chtimes(f, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	s := backup(t, r, src)
	if s.Stats.FilesChanged != 1 {
		t.Fatalf("the edit was missed: %+v", s.Stats)
	}
	sameTree(t, src, restored(t, r, "latest", src))
}

func TestBrowse(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := sampleTree(t)
	backup(t, r, src)
	root, _ := SnapshotPath(src)
	es, err := r.List(ctx, "latest", root)
	if err != nil || len(es) != 8 || es[0].Type != TypeDir || es[7].Name != "text.log" {
		t.Fatalf("%v %+v", err, es)
	}
	if _, err := r.List(ctx, "latest", root+"/nope"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	for q, want := range map[string]int{"BIG": 2, "f03?": 10, "*.txt": 3, "文": 1, "zzz": 0} {
		if es, err := r.Search(ctx, "latest", q, 0); err != nil || len(es) != want {
			t.Errorf("search %q: %d results, want %d (%v)", q, len(es), want, err)
		}
	}
	f, e, err := r.OpenFile(ctx, "latest", root+"/big.bin")
	if err != nil || e.Size != 700_000 {
		t.Fatal(e, err)
	}
	want := random(700_000, 1)
	if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, want) {
		t.Fatal(len(got), err)
	}
	for _, at := range []int64{0, 1, 123_456, 699_999} {
		if _, err := f.Seek(at, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, min(5000, 700_000-at))
		if _, err := io.ReadFull(f, got); err != nil || !bytes.Equal(got, want[at:at+int64(len(got))]) {
			t.Fatalf("at %d: %v", at, err)
		}
	}
	write(t, filepath.Join(src, "hello.txt"), []byte("changed"))
	backup(t, r, src)
	backup(t, r, src)
	vs, err := r.Versions(ctx, root+"/hello.txt")
	if err != nil || len(vs) != 2 || vs[0].Entry.Size != 7 || !vs[0].LastSeen.After(vs[0].Time) {
		t.Errorf("%v %+v", err, vs)
	}
}

func TestKeys(t *testing.T) {
	m := storage.NewMem()
	r, recovery, err := initWith(ctx, m, InitOptions{Passphrase: pass, KDF: fastKDF}, smallConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Init(ctx, m, InitOptions{Passphrase: pass, KDF: fastKDF}); !errors.Is(err, ErrExists) {
		t.Fatalf("second Init: %v", err)
	}
	dev, dk, err := r.AddDevice(ctx, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []Unlock{{Passphrase: pass}, {RecoveryKey: strings.ToLower(recovery)}, {DeviceSecret: dev}} {
		if o, err := Open(ctx, m, OpenOptions{Unlock: u}); err != nil || o.ID() != r.ID() {
			t.Error(err)
		}
	}
	for _, u := range []Unlock{{Passphrase: "wrong wrong wrong"}, {RecoveryKey: crypto.NewRecoveryKey()}, {DeviceSecret: crypto.NewDeviceSecret()}, {}} {
		if _, err := Open(ctx, m, OpenOptions{Unlock: u}); err == nil {
			t.Error("opened with a wrong secret")
		}
	}
	keys, err := r.Keys(ctx)
	if err != nil || len(keys) != 3 {
		t.Fatal(keys, err)
	}
	if err := r.RemoveKey(ctx, dk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, m, OpenOptions{Unlock: Unlock{DeviceSecret: dev}}); !errors.Is(err, crypto.ErrWrongSecret) {
		t.Error("a revoked device still opens the repository:", err)
	}
	errs := 0
	for _, k := range keys {
		if k.Kind != crypto.SlotDevice && r.RemoveKey(ctx, k.ID) != nil {
			errs++
		}
	}
	if errs != 1 {
		t.Errorf("the last human key must not be removable (%d refusals)", errs)
	}
	if _, err := Open(ctx, storage.NewMem(), OpenOptions{Unlock: Unlock{Passphrase: pass}}); !errors.Is(err, ErrNoRepository) {
		t.Error(err)
	}
	// A repository that lost its config must never be mistaken for an empty destination.
	backup(t, r, sampleTree(t))
	m.Delete(ctx, "config")
	if _, _, err := Init(ctx, m, InitOptions{Passphrase: pass, KDF: fastKDF}); !errors.Is(err, ErrExists) {
		t.Errorf("Init over a damaged repository: %v", err)
	}
}

func dataKeys(t *testing.T, m *storage.Mem) []string {
	t.Helper()
	var ks []string
	if err := m.List(ctx, "data/", func(i storage.Info) error { ks = append(ks, i.Key); return nil }); err != nil {
		t.Fatal(err)
	}
	return ks
}

// Any single corrupted object must be noticed, never silently accepted, and
// the next backup must repair the damage while the files still exist.
func TestCorruptionIsFoundAndHealed(t *testing.T) {
	src := sampleTree(t)
	for name, damage := range map[string]func(*storage.Mem, string){
		"bit flip": func(m *storage.Mem, k string) { m.Mutate(k, func(b []byte) []byte { b[len(b)/3] ^= 4; return b }) },
		"truncate": func(m *storage.Mem, k string) { m.Mutate(k, func(b []byte) []byte { return b[:len(b)/2] }) },
		"missing":  func(m *storage.Mem, k string) { m.Delete(ctx, k) },
	} {
		t.Run(name, func(t *testing.T) {
			probe := storage.NewMem()
			backup(t, testRepo(t, probe), src)
			for i := range dataKeys(t, probe) {
				m := storage.NewMem()
				r := testRepo(t, m)
				backup(t, r, src)
				ks := dataKeys(t, m)
				if i >= len(ks) {
					continue
				}
				damage(m, ks[i])
				r2 := reopen(t, m)
				res, err := r2.Check(ctx, CheckOptions{ReadData: true})
				if err != nil {
					t.Fatal(err)
				}
				if res.OK() {
					t.Fatalf("%s of %s was not noticed", name, ks[i])
				}
				// A restore must fail loudly for what is broken and never write wrong bytes.
				target := t.TempDir()
				rr, err := r2.Restore(ctx, RestoreOptions{SnapshotID: "latest", Target: target})
				if err == nil && len(rr.Errors) == 0 {
					t.Fatalf("restore did not report the damage to %s", ks[i])
				}
				sp, _ := SnapshotPath(src)
				base, _ := restorePath(target, sp)
				filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
					if err == nil && d.Type().IsRegular() {
						rel, _ := filepath.Rel(base, p)
						a, _ := os.ReadFile(filepath.Join(src, rel))
						b, _ := os.ReadFile(p)
						if !bytes.Equal(a, b) {
							t.Errorf("%s was restored with wrong contents", rel)
						}
					}
					return nil
				})
				r3 := reopen(t, m)
				backup(t, r3, src)
				sameTree(t, src, restored(t, reopen(t, m), "latest", src))
			}
		})
	}
}

// The provider swaps two of our own valid objects.
func TestSwappedObjects(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	backup(t, r, src)
	os.Remove(filepath.Join(src, "hello.txt"))
	backup(t, r, src)
	var ks []string
	m.List(ctx, "snapshots/", func(i storage.Info) error { ks = append(ks, i.Key); return nil })
	a, _ := m.Get(ctx, ks[0], 0, -1)
	m.Put(ctx, ks[1], a)
	r = reopen(t, m)
	if snaps, bad, err := r.readSnapshots(ctx); err != nil || len(bad) != 1 || !errors.Is(bad[strings.TrimPrefix(ks[1], "snapshots/")], crypto.ErrAuth) || len(snaps) != 1 {
		t.Errorf("a snapshot under another name was accepted: %v %v %v", snaps, bad, err)
	}
	if _, err := r.Prune(ctx, PruneOptions{}); err == nil {
		t.Error("prune ran although it cannot know what a snapshot needs")
	}
}

// crash runs op against a store that dies after n successful writes, for every
// n, and calls check on what is left behind.
func crash(t *testing.T, setup func(m *storage.Mem) *Repo, op func(r *Repo) error, check func(t *testing.T, m *storage.Mem)) int {
	t.Helper()
	for n := int64(0); ; n++ {
		m := storage.NewMem()
		r := setup(m)
		var writes atomic.Int64
		dead := errors.New("power failure")
		m.SetHook(func(o, key string) error {
			if (o == "put" || o == "delete") && writes.Add(1) > n {
				return dead
			}
			return nil
		})
		err := op(r)
		m.SetHook(nil)
		// The dead process cannot release its lock. Someone clears it later.
		m.List(ctx, "locks/", func(i storage.Info) error { return m.Delete(ctx, i.Key) })
		check(t, m)
		if t.Failed() {
			t.Fatalf("failed with a crash after %d writes", n)
		}
		if err == nil {
			return int(n)
		}
		if n > 500 {
			t.Fatal("never finishes")
		}
	}
}

func TestCrashDuringBackup(t *testing.T) {
	src := sampleTree(t)
	first := filepath.Join(t.TempDir(), "first")
	write(t, filepath.Join(first, "a"), random(50_000, 9))
	n := crash(t,
		func(m *storage.Mem) *Repo { r := testRepo(t, m); backup(t, r, first); return r },
		func(r *Repo) error {
			_, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "test", NoDefaultExcludes: true})
			return err
		},
		func(t *testing.T, m *storage.Mem) {
			r := reopen(t, m)
			mustCheck(t, r)
			snaps, err := r.Snapshots(ctx)
			if err != nil || len(snaps) < 1 {
				t.Fatal(len(snaps), err)
			}
			for _, s := range snaps { // every visible snapshot is complete
				sameTree(t, s.Sources[0], restored(t, r, s.ID, s.Sources[0]))
			}
			backup(t, r, src) // and the next backup simply works
			sameTree(t, src, restored(t, reopen(t, m), "latest", src))
		})
	t.Logf("survived a crash at each of %d writes", n)
}

func objects(t *testing.T, m *storage.Mem, prefix string) int {
	n := 0
	if err := m.List(ctx, prefix, func(storage.Info) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

// pruneScene leaves a repository in which some packs are unused and some are
// half-used, and returns what the surviving snapshot should contain.
func pruneScene(t *testing.T, m *storage.Mem, src string) *Repo {
	r := testRepo(t, m)
	for i := range 12 {
		write(t, filepath.Join(src, "churn", fmt.Sprint(i)), random(20_000, uint64(1000+i)))
	}
	s1 := backup(t, r, src)
	for i := range 12 {
		if i%3 != 0 {
			os.Remove(filepath.Join(src, "churn", fmt.Sprint(i)))
		}
	}
	os.Remove(filepath.Join(src, "big.bin"))
	os.Remove(filepath.Join(src, "copy of big.bin"))
	backup(t, r, src)
	if err := r.RemoveSnapshots(ctx, []string{s1.ID}); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPrune(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := pruneScene(t, m, src)
	before := objects(t, m, "data/")
	dry, err := r.Prune(ctx, PruneOptions{DryRun: true})
	if err != nil || objects(t, m, "data/") != before || objects(t, m, "trash/") != 0 {
		t.Fatal("a dry run changed something", err)
	}
	res, err := r.Prune(ctx, PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.TrashedPacks == 0 || res.RepackedPacks == 0 || res.DeletedPacks != 0 || dry.TrashedPacks != res.TrashedPacks {
		t.Errorf("first run: %+v, dry run: %+v", res, dry)
	}
	if objects(t, m, "data/") < before {
		t.Error("the first run deleted packs")
	}
	mustCheck(t, reopen(t, m))
	sameTree(t, src, restored(t, reopen(t, m), "latest", src))

	r.now = func() time.Time { return time.Now().Add(6 * 24 * time.Hour) }
	if res, err = r.Prune(ctx, PruneOptions{}); err != nil || res.DeletedPacks != 0 {
		t.Errorf("deleted inside the grace period: %+v %v", res, err)
	}
	r.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	if res, err = r.Prune(ctx, PruneOptions{MinRetention: 90 * 24 * time.Hour}); err != nil || res.DeletedPacks != 0 {
		t.Errorf("deleted what the provider bills anyway: %+v %v", res, err)
	}
	if res, err = r.Prune(ctx, PruneOptions{}); err != nil || res.DeletedPacks == 0 || res.PendingPacks != 0 {
		t.Errorf("did not delete expired trash: %+v %v", res, err)
	}
	if n := objects(t, m, "trash/"); n != 0 {
		t.Errorf("%d trash records left", n)
	}
	if after := objects(t, m, "data/"); after != res.LivePacks {
		t.Errorf("%d packs stored, %d live", after, res.LivePacks)
	}
	mustCheck(t, reopen(t, m))
	sameTree(t, src, restored(t, reopen(t, m), "latest", src))
	if res, err = r.Prune(ctx, PruneOptions{}); err != nil || res.TrashedPacks+res.DeletedPacks+res.RepackedPacks != 0 {
		t.Errorf("a second prune found more to do: %+v %v", res, err)
	}
}

func TestCrashDuringPrune(t *testing.T) {
	for _, late := range []bool{false, true} {
		src := ""
		n := crash(t,
			func(m *storage.Mem) *Repo {
				src = sampleTree(t)
				r := pruneScene(t, m, src)
				if late { // crash in the run that really deletes
					if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
						t.Fatal(err)
					}
					r.now = func() time.Time { return time.Now().Add(30 * 24 * time.Hour) }
				}
				return r
			},
			func(r *Repo) error { _, err := r.Prune(ctx, PruneOptions{}); return err },
			func(t *testing.T, m *storage.Mem) {
				r := reopen(t, m)
				mustCheck(t, r)
				sameTree(t, src, restored(t, r, "latest", src))
				backup(t, r, src)
				// Prune again, twice, with the grace period over in between.
				for _, days := range []int{0, 40, 80} {
					r.now = func() time.Time { return time.Now().Add(time.Duration(days) * 24 * time.Hour) }
					if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				mustCheck(t, reopen(t, m))
				sameTree(t, src, restored(t, reopen(t, m), "latest", src))
				if n := objects(t, m, "trash/"); n != 0 {
					t.Errorf("%d trash records never go away", n)
				}
			})
		t.Logf("late=%v: survived a crash at each of %d writes", late, n)
	}
}

// Another computer's backup ignores the locks and builds on packs that a prune
// condemns at the same time. The snapshot must stay readable throughout.
func TestPruneRacesBackup(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := testRepo(t, m)
	s1 := backup(t, r, src)
	other := t.TempDir()
	write(t, filepath.Join(other, "x"), []byte("x"))
	backup(t, r, other)

	slow := reopen(t, m) // has loaded the index in which all packs are live
	idx, err := slow.loadIndex(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Snapshot(ctx, s1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveSnapshots(ctx, []string{s1.ID}); err != nil {
		t.Fatal(err)
	}
	if res, err := r.Prune(ctx, PruneOptions{}); err != nil || res.TrashedPacks == 0 {
		t.Fatal(res, err)
	}
	if !idx.hasLive(snap.Tree) {
		t.Fatal("the scenario is broken")
	}
	js := []byte(fmt.Sprintf(`{"time":%q,"host":"slow","os":%q,"sources":[%q],"tree":%q}`,
		time.Now().Format(time.RFC3339Nano), runtime.GOOS, src, snap.Tree))
	if _, err := slow.putMeta(ctx, "snapshot", "snapshots", js); err != nil {
		t.Fatal(err)
	}
	sameTree(t, src, restored(t, reopen(t, m), "latest", src))

	r.now = func() time.Time { return time.Now().Add(365 * 24 * time.Hour) } // the grace period is long over
	res, err := r.Prune(ctx, PruneOptions{})
	if err != nil || res.RecoveredPacks == 0 {
		t.Fatalf("needed packs were not recovered: %+v %v", res, err)
	}
	r2 := reopen(t, m)
	mustCheck(t, r2)
	sameTree(t, src, restored(t, r2, "latest", src))
}

// A damaged pack and a good copy of the same blobs: prune must keep the good one.
func TestPruneKeepsTheGoodCopy(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := t.TempDir()
	write(t, filepath.Join(src, "f"), random(40_000, 5))
	backup(t, r, src)
	bad := dataKeys(t, m)
	for _, k := range bad {
		m.Mutate(k, func(b []byte) []byte { b[10] ^= 1; return b })
	}
	r = reopen(t, m)
	if res, err := r.Check(ctx, CheckOptions{ReadData: true}); err != nil || res.OK() {
		t.Fatal(res, err)
	}
	backup(t, r, src)
	for _, days := range []int{0, 30, 60} {
		r.now = func() time.Time { return time.Now().Add(time.Duration(days) * 24 * time.Hour) }
		snaps, _ := r.Snapshots(ctx)
		if len(snaps) == 2 {
			if err := r.RemoveSnapshots(ctx, []string{snaps[1].ID}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range bad {
		if _, err := m.Stat(ctx, k); err == nil {
			t.Errorf("damaged %s is still there", k)
		}
	}
	r = reopen(t, m)
	mustCheck(t, r)
	sameTree(t, src, restored(t, r, "latest", src))
}

func TestPruneRefusals(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	s := backup(t, r, sampleTree(t))
	if err := r.RemoveSnapshots(ctx, []string{s.ID}); err == nil {
		t.Error("removed the last snapshot")
	}
	if _, err := r.Prune(ctx, PruneOptions{Grace: time.Hour}); err == nil {
		t.Error("accepted a one-hour grace period")
	}
	m.Delete(ctx, "snapshots/"+s.ID)
	if _, err := reopen(t, m).Prune(ctx, PruneOptions{}); err == nil {
		t.Error("pruned a repository whose snapshots have vanished")
	}
}

func TestPruneStopsOnDamagedListing(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	backup(t, r, src)
	idx, _ := r.loadIndex(ctx, true)
	for _, p := range idx.all() {
		if p.kind == crypto.Tree {
			m.Delete(ctx, packKey(p.id))
		}
	}
	n := objects(t, m, "data/")
	if _, err := reopen(t, m).Prune(ctx, PruneOptions{}); err == nil {
		t.Error("pruned although it could not know what is needed")
	}
	if objects(t, m, "data/") != n || objects(t, m, "trash/") != 0 {
		t.Error("something was deleted")
	}
}

func TestLocks(t *testing.T) {
	m := storage.NewMem()
	a, b := testRepo(t, m), reopen(t, m)
	src := sampleTree(t)
	_, un1, err := a.lock(ctx, lockShared)
	if err != nil {
		t.Fatal(err)
	}
	if _, un2, err := b.lock(ctx, lockShared); err != nil {
		t.Errorf("two backups must be able to run together: %v", err)
	} else {
		un2.release()
	}
	var le *LockedError
	if _, err := b.Prune(ctx, PruneOptions{}); !errors.As(err, &le) || le.Kind != lockShared {
		t.Errorf("prune during a backup: %v", err)
	}
	un1.release()
	_, un1, err = a.lock(ctx, lockExclusive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Backup(ctx, BackupOptions{Sources: []string{src}}); !errors.As(err, &le) {
		t.Errorf("backup during a prune: %v", err)
	}
	un1.release()
	backup(t, b, src)
	if n := objects(t, m, "locks/"); n != 0 {
		t.Errorf("%d locks left", n)
	}
	// Garbage in locks/ must not block anyone.
	m.Put(ctx, "locks/garbage", []byte("nonsense"))
	backup(t, b, src)
}

func TestUnreadableFileKeepsOldVersion(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	f := filepath.Join(src, "outlook.pst")
	write(t, f, []byte("version one"))
	write(t, filepath.Join(src, "other"), []byte("x"))
	backup(t, r, src)
	write(t, f, []byte("version two!"))
	unlock := makeUnreadable(t, f)
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "test", NoDefaultExcludes: true})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !s.Partial() || len(s.Errors) != 1 || !s.Errors[0].Stale {
		t.Fatalf("%+v", s.Errors)
	}
	root, _ := SnapshotPath(src)
	rd, e, err := r.OpenFile(ctx, s.ID, root+"/outlook.pst")
	if err != nil || !e.Stale {
		t.Fatal(e, err)
	}
	if b, _ := io.ReadAll(rd); string(b) != "version one" {
		t.Errorf("got %q", b)
	}
	s = backup(t, r, src) // readable again
	if s.Stats.FilesChanged != 1 {
		t.Errorf("%+v", s.Stats)
	}
}

func TestDisconnectedDrive(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	write(t, filepath.Join(a, "1"), []byte("one"))
	write(t, filepath.Join(b, "2"), []byte("two"))
	backup(t, r, a, b)
	os.RemoveAll(b)
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{a, b}, Host: "test", NoDefaultExcludes: true})
	if err != nil || !s.Partial() {
		t.Fatal(s, err)
	}
	p, _ := SnapshotPath(filepath.Join(b, "2"))
	if _, _, err := r.OpenFile(ctx, s.ID, p); err != nil {
		t.Errorf("the disconnected folder dropped out of the backup: %v", err)
	}
	os.RemoveAll(a)
	if _, err := r.Backup(ctx, BackupOptions{Sources: []string{a, b}, Host: "test"}); err == nil {
		t.Error("made a backup of nothing")
	}
}

func TestExcludes(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	for _, f := range []string{"keep.txt", "a.iso", "sub/b.ISO", "build/out.o", "sub/build/x", "cache/tagged", "dest/backup", "x/y/z/skip me/f", "file named build/ok"} {
		write(t, filepath.Join(src, f), []byte(f))
	}
	write(t, filepath.Join(src, "cache", "CACHEDIR.TAG"), []byte(cacheTag))
	write(t, filepath.Join(src, "dest", localMarker), nil)
	skipped := map[string]string{}
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{src},
		Excludes: []string{"*.iso", "build/", filepath.Join(src, "x", "**", "skip*"), "# comment", ""},
		OnSkip:   func(p, why string) { rel, _ := filepath.Rel(src, p); skipped[filepath.ToSlash(rel)] = why }})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a.iso", "build", "cache", "dest", "sub/build", "x/y/z/skip me"}
	if runtime.GOOS != "linux" {
		want = append(want, "sub/b.ISO")
	}
	for _, w := range want {
		if skipped[w] == "" {
			t.Errorf("%s was not excluded", w)
		}
	}
	if int(s.Stats.Excluded) != len(skipped) || len(skipped) != len(want) {
		t.Errorf("excluded %v", skipped)
	}
	for _, p := range []string{"*", "/", "**", "!x"} {
		if CheckExclude(p) == nil {
			t.Errorf("accepted pattern %q", p)
		}
	}
}

func TestRestoreModes(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	write(t, filepath.Join(src, "same"), []byte("same"))
	write(t, filepath.Join(src, "edited"), []byte("original"))
	write(t, filepath.Join(src, "deleted"), []byte("gone"))
	backup(t, r, src)
	write(t, filepath.Join(src, "edited"), []byte("mine now"))
	os.Remove(filepath.Join(src, "deleted"))
	read := func(n string) string { b, _ := os.ReadFile(filepath.Join(src, n)); return string(b) }

	res, err := r.Restore(ctx, RestoreOptions{DryRun: true})
	if err != nil || res.Files != 1 || res.Skipped != 2 || read("deleted") != "" {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if res, err = r.Restore(ctx, RestoreOptions{}); err != nil || res.Files != 1 || read("edited") != "mine now" || read("deleted") != "gone" {
		t.Fatalf("never: %+v %v", res, err)
	}
	os.Chmod(filepath.Join(src, "edited"), 0o444) // read-only files can be replaced too
	if res, err = r.Restore(ctx, RestoreOptions{Overwrite: OverwriteChanged}); err != nil || res.Files != 1 || res.Skipped != 2 || read("edited") != "original" {
		t.Fatalf("changed: %+v %v", res, err)
	}
	if res, err = r.Restore(ctx, RestoreOptions{Overwrite: OverwriteAlways}); err != nil || res.Files != 3 {
		t.Fatalf("always: %+v %v", res, err)
	}
	p, _ := SnapshotPath(filepath.Join(src, "same"))
	out := t.TempDir()
	if res, err = r.Restore(ctx, RestoreOptions{Paths: []string{p, p}, Target: out}); err != nil || res.Files != 1 {
		t.Fatalf("one file: %+v %v", res, err)
	}
	ds, _ := filepath.Glob(filepath.Join(src, partialStart+"*"))
	if len(ds) != 0 {
		t.Errorf("partial files left: %v", ds)
	}
}

func TestDryRunBackup(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	n := objects(t, m, "")
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{sampleTree(t)}, DryRun: true})
	if err != nil || s.ID != "" || s.Stats.FilesNew != 46 || s.Stats.BytesUploaded == 0 {
		t.Fatal(s, err)
	}
	if objects(t, m, "") != n {
		t.Error("a dry run wrote something")
	}
}

func TestCancel(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	c, cancel := context.WithCancel(ctx)
	var puts atomic.Int64
	m.SetHook(func(op, key string) error {
		if op == "put" && strings.HasPrefix(key, "data/") && puts.Add(1) == 3 {
			cancel()
		}
		return nil
	})
	if _, err := r.Backup(c, BackupOptions{Sources: []string{src}}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	m.SetHook(nil)
	if objects(t, m, "index/") == 0 || objects(t, m, "locks/") != 0 {
		t.Error("finished packs were not indexed, or the lock was left behind")
	}
	s := backup(t, r, src)
	if s.Stats.BytesNew >= 1_300_000 {
		t.Errorf("the second try started from zero: %+v", s.Stats)
	}
	sameTree(t, src, restored(t, reopen(t, m), "latest", src))
}

func TestHugeDirectoryIsSplit(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	idx, _ := r.loadIndex(ctx, false)
	s := r.newSaver(ctx, idx, 0, false, false)
	var nodes []*node
	for i := range 40_000 {
		n := &node{Type: TypeFile, Size: int64(i), Content: []crypto.ID{r.keys.BlobID(crypto.Data, []byte{byte(i), byte(i >> 8)})}}
		n.setName(fmt.Sprintf("file %07d", i))
		nodes = append(nodes, n)
	}
	id, err := s.saveTree(nodes)
	if err != nil {
		t.Fatal(err)
	}
	before := s.bytesNew.Load()
	nodes[20_000].Size++
	id2, err := s.saveTree(nodes)
	if err != nil || id2 == id {
		t.Fatal(err)
	}
	if d := s.bytesNew.Load() - before; d > 400_000 {
		t.Errorf("one changed file stored %d bytes of listing again", d)
	}
	if err := s.finish(); err != nil {
		t.Fatal(err)
	}
	got, err := r.loadTree(ctx, idx, id2)
	if err != nil || len(got.Nodes) != 40_000 || got.Nodes[20_000].Size != 20_001 || len(got.Parts) == 0 {
		t.Fatal(err)
	}
}
