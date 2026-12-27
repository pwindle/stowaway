package repo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"stowaway/internal/storage"
)

// A process that is killed cannot write a last index object, so the next backup
// has to find by itself what arrived.
func TestResumeKilledBackup(t *testing.T) {
	src := t.TempDir()
	for i := range 40 {
		write(t, filepath.Join(src, string(rune('a'+i%26))+strings.Repeat("x", i/26)), random(400_000, uint64(i+1)))
	}
	for _, sameComputer := range []bool{true, false} {
		m := storage.NewMem()
		r := testRepo(t, m)
		cacheDir := r.cache.root
		var puts atomic.Int64
		m.SetHook(func(op, key string) error {
			if op == "put" && strings.HasPrefix(key, "data/") {
				puts.Add(1)
			}
			if op == "put" && (puts.Load() > 100 || strings.HasPrefix(key, "index/")) {
				return errors.New("killed")
			}
			return nil
		})
		if _, err := r.Backup(ctx, BackupOptions{Sources: []string{src}, Host: "test", NoDefaultExcludes: true}); err == nil {
			t.Fatal("the backup survived")
		}
		m.SetHook(nil)
		m.List(ctx, "locks/", func(i storage.Info) error { return m.Delete(ctx, i.Key) })
		var arrived int64
		m.List(ctx, "data/", func(i storage.Info) error { arrived += i.Size; return nil })
		if arrived == 0 || objects(t, m, "index/") != 0 {
			t.Fatal("not the situation to test", arrived, objects(t, m, "index/"))
		}
		if !sameComputer {
			cacheDir = t.TempDir()
		}
		r, err := Open(ctx, m, OpenOptions{Unlock: Unlock{Passphrase: pass}, CacheDir: cacheDir})
		if err != nil {
			t.Fatal(err)
		}
		s := backup(t, r, src)
		var total int64
		m.List(ctx, "data/", func(i storage.Info) error { total += i.Size; return nil })
		sent := s.Stats.BytesUploaded
		t.Logf("same computer %v: %d bytes had arrived, %d were sent after, %d are stored", sameComputer, arrived, sent, total)
		if again := total - 16_216_466; sameComputer && again > arrived/20 {
			t.Errorf("%d of the %d bytes that had arrived were sent again", again, arrived)
		}
		mustCheck(t, reopen(t, m))
		sameTree(t, src, restored(t, reopen(t, m), "latest", src))
		if _, ok := r.cache.get(".", unfinished); ok {
			t.Error("a finished backup still counts as interrupted")
		}
	}
}

func TestLeftoversOfKilledRestore(t *testing.T) {
	src, out := t.TempDir(), t.TempDir()
	past := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	write(t, filepath.Join(src, "sub", "file"), random(1000, 1))
	os.Chtimes(filepath.Join(src, "sub"), past, past)
	r := testRepo(t, storage.NewMem())
	backup(t, r, src)
	p, _ := SnapshotPath(src)
	to := filepath.Join(out, filepath.FromSlash(p), "sub")

	mine := partialName()
	host := strings.Split(strings.TrimPrefix(mine, partialStart), "-")[0]
	dead := partialStart + host + "-999999999-1"
	other := partialStart + "00000000-999999999-1"
	oldOther := partialStart + "00000000-999999999-2"
	users := "stowaway-partial-notes.txt"
	for _, n := range []string{dead, other, oldOther, mine + "7", users} {
		write(t, filepath.Join(to, n), []byte("x"))
	}
	os.Chtimes(filepath.Join(to, oldOther), past, past)
	m := r.madeFolders() // as if the killed restore had made it
	m.add(to)
	m.close()
	if _, err := r.Restore(ctx, RestoreOptions{Target: out}); err != nil {
		t.Fatal(err)
	}
	for n, stays := range map[string]bool{dead: false, oldOther: false, other: true, mine + "7": true, users: true, "file": true} {
		if _, err := os.Stat(filepath.Join(to, n)); (err == nil) != stays {
			t.Errorf("%s: is there: %v, should be: %v", n, err == nil, stays)
		}
	}
	if fi, _ := os.Stat(to); !fi.ModTime().Equal(past) {
		t.Error("the folder of the killed restore did not get its time:", fi.ModTime())
	}
	// The user's own folder keeps its time.
	now := time.Now().Truncate(time.Second)
	os.Chtimes(to, now, now)
	if _, err := r.Restore(ctx, RestoreOptions{Target: out}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(to); !fi.ModTime().Equal(now) {
		t.Error("the time of an existing folder changed:", fi.ModTime())
	}
	// Leftovers are no files of the user.
	s := backup(t, r, to)
	if s.Stats.Files != 2 { // file and users
		t.Error("backed up files:", s.Stats.Files)
	}
}

func TestRestoreSpeed(t *testing.T) {
	if os.Getenv("STOWAWAY_SPEED") == "" {
		t.Skip("a measurement")
	}
	src := t.TempDir()
	for i := range 5000 {
		write(t, filepath.Join(src, string(rune('a'+i%26)), time.Duration(i).String()), random(8000, uint64(i+1)))
	}
	r := testRepo(t, storage.NewMem())
	backup(t, r, src)
	for range 3 {
		start := time.Now()
		if _, err := r.Restore(ctx, RestoreOptions{Target: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		t.Log("5000 small files:", time.Since(start))
	}
}
