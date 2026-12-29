package repo

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// lookAt lists every folder of a snapshot and reads every file, one at a time.
func lookAt(t *testing.T, r *Repo, snap string) map[string]string {
	t.Helper()
	out := map[string]string{}
	var walk func(p string)
	walk = func(p string) {
		entries, err := r.List(ctx, snap, p)
		if err != nil {
			t.Fatal(p, err)
		}
		for _, e := range entries {
			switch at := path.Join(p, e.Name); e.Type {
			case TypeDir:
				out[at] = "folder"
				walk(at)
			case TypeFile:
				f, _, err := r.OpenFile(ctx, snap, at)
				if err != nil {
					t.Fatal(at, err)
				}
				b, err := io.ReadAll(f)
				if err != nil {
					t.Fatal(at, err)
				}
				out[at] = string(b)
			}
		}
	}
	walk("/")
	return out
}

// traffic counts what is read, by the first part of the key.
type traffic struct {
	mu   sync.Mutex
	gets map[string]int
}

func watch(m *storage.Mem) *traffic {
	w := &traffic{gets: map[string]int{}}
	m.SetHook(func(op, key string) error {
		if op == "get" {
			top, _, _ := strings.Cut(key, "/")
			w.mu.Lock()
			w.gets[top]++
			w.mu.Unlock()
		}
		return nil
	})
	return w
}

func mapsAt(t *testing.T, m *storage.Mem) (keys []string) {
	t.Helper()
	if err := m.List(ctx, "maps/", func(i storage.Info) error { keys = append(keys, i.Key); return nil }); err != nil {
		t.Fatal(err)
	}
	return keys
}

// A device that has nothing yet can look at everything without the index, after
// many backups and after a prune.
func TestLookAroundWithMaps(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := pruneScene(t, m, src)
	check := func(when string) {
		t.Helper()
		snaps, err := r.Snapshots(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range snaps {
			want := lookAt(t, r, s.ID) // it has the index
			if len(want) < 10 {
				t.Fatal(when, "too little to look at")
			}
			fresh := reopen(t, m)
			w := watch(m)
			got := lookAt(t, fresh, s.ID)
			m.SetHook(nil)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %d things with the maps, %d with the index", when, len(got), len(want))
			}
			if w.gets["index"]+w.gets["trash"] > 0 || w.gets["maps"] == 0 {
				t.Errorf("%s: read %v", when, w.gets)
			}
		}
	}
	check("at first")
	for i := range 25 {
		write(t, filepath.Join(src, "often", fmt.Sprint(i%7)), random(3000, uint64(5000+i)))
		backup(t, r, src)
	}
	check("after many backups")
	if n := len(mapsAt(t, m)); n > 3 {
		t.Errorf("%d maps", n)
	}
	for range 2 { // the second one deletes for good what the first condemned
		if _, err := r.Prune(ctx, PruneOptions{MaxRepackBytes: 1 << 40}); err != nil {
			t.Fatal(err)
		}
	}
	check("after a prune")
	mustCheck(t, reopen(t, m))

	// A path that is not there is no reason to read the index.
	fresh := reopen(t, m)
	w := watch(m)
	if _, err := fresh.List(ctx, "latest", "/no/such/folder"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	m.SetHook(nil)
	if w.gets["index"] > 0 {
		t.Error("read the index")
	}
	// Reading many things at once still uses the index.
	if hits, err := fresh.Search(ctx, "latest", "*", 1000); err != nil || len(hits) == 0 {
		t.Error(hits, err)
	}
}

// Whatever happens to the maps, the backup looks the same.
func TestBrokenMaps(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := testRepo(t, m)
	one := filepath.Join(src, "deep")
	backup(t, r, one)
	early := mapsAt(t, m)[0]
	earlyMap, err := m.Get(ctx, early, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	backup(t, r, src)
	want := lookAt(t, r, "latest")
	good := map[string][]byte{}
	for _, k := range mapsAt(t, m) {
		if good[k], err = m.Get(ctx, k, 0, -1); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		m.SetHook(nil)
		for _, k := range mapsAt(t, m) {
			m.Delete(ctx, k)
		}
		for k, b := range good {
			m.Put(ctx, k, b)
		}
	}
	change := func(f func(k string, b []byte) []byte) func() {
		return func() {
			for k, b := range good {
				m.Put(ctx, k, f(k, bytes.Clone(b)))
			}
		}
	}
	for name, harm := range map[string]func(){
		"none":        func() { m.List(ctx, "maps/", func(i storage.Info) error { return m.Delete(ctx, i.Key) }) },
		"header":      change(func(_ string, b []byte) []byte { b[len(mapMagic)+30] ^= 1; return b }),
		"last block":  change(func(_ string, b []byte) []byte { b[len(b)-1] ^= 1; return b }),
		"cut":         change(func(_ string, b []byte) []byte { return b[:len(b)/2] }),
		"empty":       change(func(string, []byte) []byte { return nil }),
		"new format":  change(func(_ string, b []byte) []byte { b[4] = 9; return b }),
		"huge header": change(func(_ string, b []byte) []byte { binary.BigEndian.PutUint32(b[5:], 1<<31); return b }),
		"out of date": func() {
			for k := range good {
				m.Delete(ctx, k)
			}
			m.Put(ctx, early, earlyMap)
		},
		"another name": change(func(string, []byte) []byte { return earlyMap }),
		"unreadable": func() {
			m.SetHook(func(op, key string) error {
				if strings.HasPrefix(key, "maps/") {
					return storage.Permanent(errors.New("not allowed"))
				}
				return nil
			})
		},
		"vanishes meanwhile": func() {
			m.SetHook(func(op, key string) error {
				if op == "get" && strings.HasPrefix(key, "maps/") {
					return storage.ErrNotExist
				}
				return nil
			})
		},
	} {
		reset()
		harm()
		if got := lookAt(t, reopen(t, m), "latest"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %d things instead of %d", name, len(got), len(want))
		}
		// The next backup works, and unless maps are refused, puts it right.
		write(t, filepath.Join(src, "new"), random(100, 77))
		b := reopen(t, m)
		backup(t, b, src)
		m.SetHook(nil)
		os.Remove(filepath.Join(src, "new"))
		mustCheck(t, reopen(t, m))
		snaps, _ := b.Snapshots(ctx)
		if err := b.RemoveSnapshots(ctx, []string{snaps[0].ID}); err != nil {
			t.Fatal(name, err)
		}
		if name == "unreadable" || name == "vanishes meanwhile" {
			continue
		}
		fresh := reopen(t, m)
		w := watch(m)
		lookAt(t, fresh, "latest")
		m.SetHook(nil)
		if w.gets["index"] > 0 {
			t.Errorf("%s: the next backup did not repair the maps", name)
		}
	}
}

// A backup from before there were maps gets them with the next backup, even if
// nothing changed.
func TestOldBackupGetsMaps(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	backup(t, testRepo(t, m), src)
	for _, k := range mapsAt(t, m) {
		m.Delete(ctx, k)
	}
	backup(t, reopen(t, m), src)
	if len(mapsAt(t, m)) != 1 {
		t.Fatal(mapsAt(t, m))
	}
}

// Two computers that back up at the same time do not throw away each other's maps,
// and what a computer has not read yet it does not leave out of a merged map.
func TestMapsOfTwoComputers(t *testing.T) {
	m := storage.NewMem()
	a := testRepo(t, m)
	srcA, srcB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	write(t, filepath.Join(srcA, "x"), random(5000, 1))
	backup(t, a, srcA)
	stale := reopen(t, m)
	if err := stale.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(srcB, "y"), random(5000, 2))
	s, err := reopen(t, m).Backup(ctx, BackupOptions{Sources: []string{srcB}, Host: "b", NoDefaultExcludes: true})
	if err != nil {
		t.Fatal(err)
	}
	// It knows nothing of what b did when it adds its own.
	idx, _ := stale.loadIndex(ctx, false)
	sv := stale.newSaver(ctx, idx, 1, false, false)
	if _, err := sv.save(crypto.Data, random(900, 3)); err != nil {
		t.Fatal(err)
	}
	if err := sv.finish(); err != nil {
		t.Fatal(err)
	}
	stale.updateMaps(ctx)
	fresh := reopen(t, m)
	w := watch(m)
	lookAt(t, fresh, s.ID)
	m.SetHook(nil)
	if w.gets["index"] > 0 {
		t.Error("the map of the other computer is gone")
	}
}

// Storage that keeps everything for good only costs a little more.
func TestMapsCannotBeDeleted(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := testRepo(t, m)
	m.SetHook(func(op, key string) error {
		if op == "delete" && strings.HasPrefix(key, "maps/") {
			return storage.Permanent(errors.New("locked"))
		}
		return nil
	})
	for i := range 6 {
		write(t, filepath.Join(src, "f"), random(3000, uint64(i)))
		backup(t, r, src)
	}
	m.SetHook(nil)
	want := lookAt(t, r, "latest")
	if got := lookAt(t, reopen(t, m), "latest"); !reflect.DeepEqual(got, want) {
		t.Error("something is missing")
	}
	list, _, err := reopen(t, m).storedMaps(ctx)
	if keep, _ := useful(list); err != nil || len(list) != 6 || len(keep) != 1 {
		t.Error(len(list), len(keep), err)
	}
}

// bigIndex makes up a backup of n folders with 10 files each.
func bigIndex(n int) []*packInfo {
	id := func(kind byte, i int) crypto.ID {
		return crypto.ID(NewTestSum(binary.BigEndian.AppendUint64([]byte{kind}, uint64(i))))
	}
	var packs []*packInfo
	fill := func(kind crypto.Kind, blobs, per int) {
		for i := 0; i < blobs; i += per {
			p := &packInfo{id: id('p', len(packs)), kind: kind, size: uint32(per * 1000)}
			for j := i; j < min(i+per, blobs); j++ {
				p.blobs = append(p.blobs, packBlob{id: id(byte(kind), j), offset: uint32(j-i) * 1000, length: 1000, raw: 2000})
			}
			packs = append(packs, p)
		}
	}
	fill(crypto.Tree, n, 5000)
	fill(crypto.Data, 10*n, 60)
	return packs
}

func TestBigMap(t *testing.T) {
	const folders = 50_000 // half a million files
	m := storage.NewMem()
	r := testRepo(t, m)
	packs := bigIndex(folders)
	name := crypto.RandomHex(16)
	b := encodeMap(r.keys, name, []string{crypto.RandomHex(16)}, packs)
	if err := m.Put(ctx, "maps/"+name, b); err != nil {
		t.Fatal(err)
	}
	var reads, bytesRead int
	m.SetHook(func(op, key string) error {
		if op == "get" {
			reads++
		}
		return nil
	})
	fresh := &Repo{be: counting{m, &bytesRead}, keys: r.keys}
	idx, err := fresh.lookAround(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packs[:3] {
		want := p.blobs[len(p.blobs)/2]
		refs, err := idx.far.find(ctx, p.kind, want.id)
		if err != nil || len(refs) != 1 || refs[0].pack.id != p.id || refs[0].blob() != want {
			t.Fatal(refs, err)
		}
	}
	t.Logf("%d folders, %d files: the map takes %.1f MB, the index %.1f MB; finding 3 folders read %d KB in %d requests",
		folders, 10*folders, float64(len(b))/1e6, float64(len(encodePacks(packs)))/1e6, bytesRead>>10, reads)
	if reads > 5 || bytesRead > 400<<10 {
		t.Errorf("%d requests, %d bytes", reads, bytesRead)
	}
	n := 0
	for _, p := range packs {
		for _, want := range p.blobs {
			refs, err := idx.far.find(ctx, p.kind, want.id)
			if err != nil || len(refs) != 1 || refs[0].pack.id != p.id || refs[0].pack.size != p.size || refs[0].blob() != want {
				t.Fatal(refs, err)
			}
			n++
		}
	}
	if n != 11*folders {
		t.Fatal(n)
	}
	for _, id := range []crypto.ID{{}, {1, 2, 3}, {255, 255, 255}} {
		if refs, err := idx.far.find(ctx, crypto.Data, id); err != nil || len(refs) > 0 {
			t.Error("found something that is not there", refs, err)
		}
	}
}

type counting struct {
	storage.Backend
	n *int
}

func (c counting) Get(ctx context.Context, key string, off, length int64) ([]byte, error) {
	b, err := c.Backend.Get(ctx, key, off, length)
	*c.n += len(b)
	return b, err
}
