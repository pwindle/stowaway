package repo

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

func namesAt(t *testing.T, m *storage.Mem) (keys []string) {
	t.Helper()
	if err := m.List(ctx, "names/", func(i storage.Info) error { keys = append(keys, i.Key); return nil }); err != nil {
		t.Fatal(err)
	}
	return keys
}

func found(t *testing.T, r *Repo, snap, query string) (names []string) {
	t.Helper()
	list, err := r.Search(ctx, snap, query, 0)
	if err != nil {
		t.Fatal(query, err)
	}
	for _, e := range list {
		names = append(names, e.Name)
	}
	return names
}

func indexOf(names ...string) *nameIndex {
	x := &nameIndex{}
	for _, n := range names {
		x.add("/d", recFile, []byte(n))
	}
	return x
}

func TestSearchOrder(t *testing.T) {
	x := indexOf("my report.txt", "xreport", "Report.pdf", "REPORTING", "report", "a-Report", "Ünïcode ÄÖ.txt", "xxreport report", "İstanbul", "bad\xff\xfename", "[x]", "K")
	for q, want := range map[string][]string{
		"report":  {"Report.pdf", "report", "REPORTING", "my report.txt", "a-Report", "xxreport report", "xreport"},
		" REPORT": {"Report.pdf", "report", "REPORTING", "my report.txt", "a-Report", "xxreport report", "xreport"},
		"äö":      {"Ünïcode ÄÖ.txt"},
		"ÜNÏ":     {"Ünïcode ÄÖ.txt"},
		"stanbul": {"İstanbul"},
		"\xff":    {"bad\xff\xfename"},
		"*.txt":   {"my report.txt", "Ünïcode ÄÖ.txt"},
		"r*t":     {"report"},
		"?report": {"xreport"},
		"[xm]*t":  {"my report.txt", "xreport", "xxreport report"},
		"[x]":     {"[x]"},
		"d":       {"Report.pdf", "Ünïcode ÄÖ.txt", "bad\xff\xfename"}, // and not the folder
		"/":       nil, "/report": nil, "nothing": nil, "reportx": nil,
	} {
		hits, err := x.search(q, 100)
		var got []string
		for _, h := range hits {
			got = append(got, h.name)
		}
		slices.Sort(got)
		sorted := slices.Sorted(slices.Values(want))
		if err != nil || !slices.Equal(got, sorted) {
			t.Errorf("%q: %q %v, want %q", q, got, err, want)
		}
		if strings.Contains(q, "eport") && len(want) == 7 {
			for i, h := range hits {
				if h.name != want[i] {
					t.Errorf("%q: place %d is %q, want %q", q, i, h.name, want[i])
				}
			}
		}
	}
	for _, q := range []string{"", "  ", "[*"} {
		if _, err := x.search(q, 10); err == nil {
			t.Errorf("%q was accepted", q)
		}
	}
	if hits, _ := x.search("*", 3); len(hits) != 3 {
		t.Error(hits)
	}
	if hits, err := (&nameIndex{}).search("x", 3); len(hits) != 0 || err != nil {
		t.Error(hits, err)
	}
}

// The fast search finds exactly what looking at every name does.
func TestSearchAgreesWithSlowOne(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	letters := []rune("abAB. -ÄäßИи")
	word := func(n int) string {
		var b strings.Builder
		for range 1 + rng.IntN(n) {
			b.WriteRune(letters[rng.IntN(len(letters))])
		}
		return b.String()
	}
	var names []string
	for range 3000 {
		names = append(names, word(8))
	}
	x := indexOf(names...)
	for range 400 {
		q := word(3)
		if strings.TrimSpace(q) == "" {
			continue
		}
		want := 0
		for _, n := range names {
			if strings.Contains(strings.ToLower(n), strings.ToLower(strings.TrimSpace(q))) {
				want++
			}
		}
		if hits, err := x.search(q, 1<<30); err != nil || len(hits) != want {
			t.Fatalf("%q: %d, want %d, %v", q, len(hits), want, err)
		}
	}
}

// A device without the index searches with the list of names, and is right after
// every change.
func TestSearchWithNames(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := testRepo(t, m)
	first := backup(t, r, src)
	look := func(what, snap string, listed bool, want ...string) {
		t.Helper()
		fresh := reopen(t, m)
		w := watch(m)
		got := found(t, fresh, snap, "find me")
		m.SetHook(nil)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
		if used := w.gets["index"] == 0; used != listed {
			t.Errorf("%s: read %v", what, w.gets)
		}
	}
	look("nothing", "latest", true)
	write(t, filepath.Join(src, "deep", "Find me.txt"), []byte("12345"))
	second := backup(t, r, src)
	look("new file", "latest", true, "Find me.txt")
	look("older snapshot", first.ID, false)
	if e, err := reopen(t, m).Search(ctx, "latest", "find me", 0); err != nil || len(e) != 1 || e[0].Size != 5 || e[0].ModTime.IsZero() ||
		!strings.HasSuffix(e[0].Path, "/deep/Find me.txt") {
		t.Error(e, err)
	}
	os.Rename(filepath.Join(src, "deep"), filepath.Join(src, "find me too"))
	backup(t, r, src)
	look("renamed folder", "latest", true, "Find me.txt", "find me too")
	look("older snapshot", second.ID, false, "Find me.txt")

	// The list of another computer is left alone, until its backups are gone.
	other := filepath.Join(t.TempDir(), "o")
	write(t, filepath.Join(other, "find me there"), []byte("x"))
	s, err := r.Backup(ctx, BackupOptions{Sources: []string{other}, Host: "other", NoDefaultExcludes: true})
	if err != nil {
		t.Fatal(err)
	}
	backup(t, r, src)
	look("other computer", s.ID, true, "find me there")
	if err := r.RemoveSnapshots(ctx, []string{s.ID}); err != nil {
		t.Fatal(err)
	}
	before := len(namesAt(t, m))
	if _, err := r.Prune(ctx, PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if after := len(namesAt(t, m)); after >= before || after == 0 {
		t.Errorf("%d objects before, %d after", before, after)
	}
	look("after the prune", "latest", true, "Find me.txt", "find me too")
}

func TestBrokenNames(t *testing.T) {
	m := storage.NewMem()
	src := sampleTree(t)
	r := testRepo(t, m)
	backup(t, r, src)
	want := found(t, r, "latest", "f0")
	if len(want) != 40 {
		t.Fatal(want)
	}
	good := map[string][]byte{}
	for _, k := range namesAt(t, m) {
		good[k], _ = m.Get(ctx, k, 0, -1)
	}
	for _, pre := range []string{"names/m1-", "names/p1-"} {
		for name, harm := range map[string]func(b []byte) []byte{
			"gone": func([]byte) []byte { return nil }, "cut": func(b []byte) []byte { return b[:len(b)/2] },
			"changed": func(b []byte) []byte { b[len(b)/2] ^= 1; return b },
		} {
			for k, b := range good {
				m.Put(ctx, k, b)
			}
			for k, b := range good {
				if strings.HasPrefix(k, pre) {
					if b = harm(slices.Clone(b)); b == nil {
						m.Delete(ctx, k)
					} else {
						m.Put(ctx, k, b)
					}
				}
			}
			if got := found(t, reopen(t, m), "latest", "f0"); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s: %d names", pre, name, len(got))
			}
			// What is gone comes back with the next backup, even if nothing changed.
			backup(t, reopen(t, m), src)
			mustCheck(t, reopen(t, m))
			if name == "changed" && pre == "names/p1-" || name == "cut" && pre == "names/p1-" {
				continue // the listing at the provider does not show it
			}
			fresh := reopen(t, m)
			w := watch(m)
			found(t, fresh, "latest", "f0")
			m.SetHook(nil)
			if w.gets["index"] > 0 {
				t.Errorf("%s %s: not repaired", pre, name)
			}
		}
	}
}

// Folders that could not be read keep their old contents, and stay findable.
func TestNamesOfKeptFolders(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	write(t, filepath.Join(a, "one"), []byte("1"))
	write(t, filepath.Join(b, "sub", "two"), []byte("2"))
	backup(t, r, a, b)
	os.Rename(b, b+"-unplugged")
	write(t, filepath.Join(a, "three"), []byte("3"))
	if _, err := r.Backup(ctx, BackupOptions{Sources: []string{a, b}, Host: "test", NoDefaultExcludes: true}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"one", "two", "three"} {
		if got := found(t, reopen(t, m), "latest", q); len(got) != 1 {
			t.Errorf("%s: %q", q, got)
		}
	}
}

// A search that is given up goes on reading for the next one.
func TestSearchGivenUp(t *testing.T) {
	m := storage.NewMem()
	backup(t, testRepo(t, m), sampleTree(t))
	r := reopen(t, m)
	c, cancel := context.WithCancel(ctx)
	m.SetHook(func(op, key string) error {
		if strings.HasPrefix(key, "names/") {
			cancel()
			time.Sleep(5 * time.Millisecond)
		}
		return nil
	})
	if _, err := r.Search(c, "latest", "big", 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got := found(t, r, "latest", "big"); len(got) != 2 {
		t.Error(got)
	}
}

// cutAll cuts made-up names into parts and returns them by their ID.
func cutAll(k *crypto.Keys, folders int, name func(dir, i int) string) (parts map[crypto.ID][]byte, size int) {
	parts = map[crypto.ID][]byte{}
	c := &partCutter{emit: func(b []byte) error {
		parts[k.BlobID(kindNames, b)] = b
		size += len(encodePart(b))
		return nil
	}}
	for d := range folders {
		dir := fmt.Sprintf("/C/Users/me/Pictures/%d/album %d", 2000+d%25, d)
		for i := range 10 {
			if n := name(d, i); n != "" {
				c.add(dir, recFile, []byte(n))
			}
		}
	}
	c.flush()
	return parts, size
}

func TestManyNames(t *testing.T) {
	const folders = 100_000 // a million files
	r := testRepo(t, storage.NewMem())
	rng := rand.New(rand.NewPCG(3, 4))
	base := make([]string, 10*folders)
	for i := range base {
		base[i] = fmt.Sprintf("IMG_%08d %x.jpg", i, rng.Uint32()>>8)
	}
	names := func(d, i int) string { return base[10*d+i] }
	parts, size := cutAll(r.keys, folders, names)
	// One new name, one gone, and one folder renamed: only the parts around change.
	next, _ := cutAll(r.keys, folders, func(d, i int) string {
		switch {
		case d == 500 && i == 3:
			return "something new"
		case d == 70_000 && i == 9:
			return ""
		}
		return names(d, i)
	})
	fresh := 0
	for id := range next {
		if parts[id] == nil {
			fresh++
		}
	}
	x := &nameIndex{}
	for d := range folders {
		dir := fmt.Sprintf("/C/%d", d)
		for i := range 10 {
			x.add(dir, recFile, []byte(names(d, i)))
		}
	}
	t.Logf("a million names: %d parts, %.1f MB; %d parts are new after two changes; %d MB in memory", len(parts), float64(size)/1e6, fresh, (2*cap(x.names)+4*cap(x.starts))>>20)
	if fresh > 4 || len(parts) < 30 {
		t.Error("the parts do not stay the same")
	}
	for _, q := range []string{"img_00999999", "nowhere", "ff", "g", "*7f*.jpg", "*"} {
		start := time.Now()
		hits, err := x.search(q, 1000)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%-14s %4d hits in %v", q, len(hits), time.Since(start).Round(10*time.Microsecond))
	}
}

func FuzzNameRecords(f *testing.F) {
	f.Add(appendRec(appendRec(nil, recDir, "/a"), recFile, "b"))
	f.Fuzz(func(t *testing.T, b []byte) {
		eachRec(b, func(byte, []byte) {})
		decodePart(b)
	})
}
