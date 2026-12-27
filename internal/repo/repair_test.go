package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

func restoreAll(t *testing.T, m storage.Backend, src string) {
	t.Helper()
	target := t.TempDir()
	res, err := reopen(t, m).Restore(ctx, RestoreOptions{Target: target})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("restore: %v %+v", err, res)
	}
	p, _ := SnapshotPath(src)
	sameTree(t, src, filepath.Join(append([]string{target}, splitPath(p)...)...))
}

func keysOf(m *storage.Mem, prefix string) (keys []string) {
	m.List(ctx, prefix, func(i storage.Info) error { keys = append(keys, i.Key); return nil })
	return keys
}

// Packs describe themselves, so losing the whole index must not lose a backup.
func TestIndexLostOrDamaged(t *testing.T) {
	for _, how := range []string{"lost", "damaged"} {
		t.Run(how, func(t *testing.T) {
			m := storage.NewMem()
			src := sampleTree(t)
			backup(t, testRepo(t, m), src)
			for _, k := range keysOf(m, "index/") {
				if how == "lost" {
					m.Delete(ctx, k)
				} else {
					m.Mutate(k, func(b []byte) []byte { b[len(b)/2] ^= 1; return b })
				}
			}
			restoreAll(t, m, src)
			if _, err := reopen(t, m).List(ctx, "latest", "/"); err != nil {
				t.Error("browsing:", err)
			}

			r := reopen(t, m)
			res := must(r.Check(ctx, CheckOptions{}))
			if len(res.Repaired) == 0 || len(res.DamagedFiles) > 0 {
				t.Errorf("check did not rebuild the index: %+v", res)
			}
			if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
				t.Fatal(err)
			}
			if res = must(reopen(t, m).Check(ctx, CheckOptions{ReadData: true})); !res.OK() || res.OrphanPacks > 0 {
				t.Errorf("still not healthy: %+v", res)
			}
			if s := backup(t, reopen(t, m), src); s.Stats.BytesUploaded > 10_000 {
				t.Errorf("%d bytes were uploaded again", s.Stats.BytesUploaded)
			}
			restoreAll(t, m, src)
		})
	}
}

// A provider that lists too little must not make us distrust good data.
func TestIncompleteListing(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	backup(t, testRepo(t, m), src)
	r := reopen(t, partialList{m})
	s := backup(t, r, src)
	if s.Stats.BytesUploaded > 10_000 || len(keysOf(m, "trash/")) > 0 {
		t.Errorf("good packs were condemned: %d bytes uploaded again, trash %v", s.Stats.BytesUploaded, keysOf(m, "trash/"))
	}
}

type partialList struct{ *storage.Mem }

func (p partialList) List(c context.Context, prefix string, fn func(storage.Info) error) error {
	if prefix == "data/" {
		return nil
	}
	return p.Mem.List(c, prefix, fn)
}

// A pack that was quarantined by mistake returns to use.
func TestQuarantineReversed(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := testRepo(t, m)
	backup(t, r, src)
	idx := must(r.loadIndex(ctx, true))
	if err := r.quarantine(ctx, idx, idx.all()); err != nil {
		t.Fatal(err)
	}
	if res := must(reopen(t, m).Check(ctx, CheckOptions{})); !res.OK() {
		t.Errorf("check condemns intact packs: %v", res.Problems)
	}
	res := must(reopen(t, m).Prune(ctx, PruneOptions{}))
	if res.RecoveredPacks != len(idx.packs) {
		t.Errorf("recovered %d of %d packs", res.RecoveredPacks, len(idx.packs))
	}
	for _, p := range must(reopen(t, m).loadIndex(ctx, true)).all() {
		if !p.live() {
			t.Errorf("pack %s is still in quarantine", p.id.Short())
		}
	}
	restoreAll(t, m, src)
}

// Directory listings that the provider lost come back from the local cache.
func TestListingsRepairedFromCache(t *testing.T) {
	for _, how := range []string{"lost", "damaged"} {
		m := storage.NewMem()
		src := sampleTree(t)
		r := testRepo(t, m)
		backup(t, r, src)
		for _, p := range must(r.loadIndex(ctx, true)).all() {
			if p.kind != crypto.Tree {
				continue
			}
			if how == "lost" {
				m.Delete(ctx, packKey(p.id))
			} else {
				m.Mutate(packKey(p.id), func(b []byte) []byte { b[40] ^= 1; return b })
			}
		}
		if res := must(r.Check(ctx, CheckOptions{})); len(res.Repaired) == 0 || !res.OK() {
			t.Errorf("%s: not repaired: %+v", how, res)
		}
		restoreAll(t, m, src)
	}
}

// One unreadable snapshot must not stand in the way of the others.
func TestDamagedSnapshotIsIsolated(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := sampleTree(t)
	bad := backup(t, r, src)
	good := backup(t, r, src)
	m.Mutate("snapshots/"+bad.ID, func(b []byte) []byte { b[30] ^= 1; return b })
	r = reopen(t, m)
	snaps := must(r.Snapshots(ctx))
	if len(snaps) != 1 || snaps[0].ID != good.ID {
		t.Fatalf("snapshots: %+v", snaps)
	}
	restoreAll(t, m, src)
	if res := must(r.Check(ctx, CheckOptions{})); res.OK() || !strings.Contains(res.Problems[0], bad.ID) {
		t.Errorf("check: %+v", res)
	}
	if err := r.RemoveSnapshots(ctx, []string{good.ID}); err == nil {
		t.Error("the last readable snapshot could be removed")
	}
	if err := r.RemoveSnapshots(ctx, []string{bad.ID}); err != nil {
		t.Error(err)
	}
	if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
		t.Error(err)
	}
}

// A file that changes while it is read is read again, not stored half and half.
func TestFileChangesWhileRead(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	src := t.TempDir()
	f := filepath.Join(src, "f")
	write(t, f, bytes.Repeat([]byte("a"), 3_000_000))
	want := bytes.Repeat([]byte("b"), 3_000_000)
	first := true
	testHookRead = func(path string) {
		if first {
			first = false
			time.Sleep(5 * time.Millisecond)
			if err := os.WriteFile(f, want, 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { testHookRead = nil }()
	s := backup(t, r, src)
	if got, err := snapFile(t, r, s.ID, f); err != nil || !bytes.Equal(got, want) {
		t.Errorf("a torn file was stored: %v, %d bytes", err, len(got))
	}
}

// Many computers and clocks: an edit within the same tick as the last backup.
func TestEditWithinClockTick(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	f := filepath.Join(src, "f")
	write(t, f, []byte("one"))
	fi, _ := os.Stat(f)
	backup(t, r, src)
	write(t, f, []byte("two"))
	os.Chtimes(f, fi.ModTime(), fi.ModTime()) // as a coarse clock would leave it
	s := backup(t, r, src)
	if got, err := snapFile(t, r, s.ID, f); err != nil || string(got) != "two" {
		t.Errorf("got %q %v", got, err)
	}
}
