package localstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

func openAt(path string, params map[string]string) (storage.Backend, error) {
	p := map[string]string{"path": path}
	for k, v := range params {
		p[k] = v
	}
	return storage.Open(context.Background(), storage.Config{Type: "local", Params: p})
}

func mustOpen(t *testing.T, path string) storage.Backend {
	t.Helper()
	b, err := openAt(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func listKeys(t *testing.T, b storage.Backend) []string {
	t.Helper()
	var keys []string
	if err := b.List(context.Background(), "", func(i storage.Info) error {
		keys = append(keys, i.Key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestConformance(t *testing.T) {
	storagetest.Run(t, mustOpen(t, filepath.Join(t.TempDir(), "repo")))
}

func TestMissingParent(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "unplugged", "backups")
	if _, err := openAt(path, nil); !errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "unplugged")); !os.IsNotExist(err) {
		t.Fatal("Open created the parent")
	}
}

func TestExpectExisting(t *testing.T) {
	dir := t.TempDir()
	expect := map[string]string{"expect_existing": "true"}
	for _, p := range []string{dir, filepath.Join(dir, "nope")} {
		if _, err := openAt(p, expect); !errors.Is(err, storage.ErrPermanent) || !strings.Contains(err.Error(), "not mounted") {
			t.Fatalf("got %v", err)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("created files: %v", entries)
	}
	mustOpen(t, dir)
	if _, err := openAt(dir, expect); err != nil {
		t.Fatal(err)
	}
}

// A drive that vanishes must not look like an empty destination.
func TestDriveVanishes(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	b := mustOpen(t, dir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	check := func(op string, err error) {
		if !errors.Is(err, storage.ErrPermanent) || errors.Is(err, storage.ErrNotExist) {
			t.Errorf("%s: %v", op, err)
		}
	}
	check("put", b.Put(ctx, "data/x", []byte("x")))
	_, err := b.Get(ctx, "data/x", 0, -1)
	check("get", err)
	_, err = b.Stat(ctx, "data/x")
	check("stat", err)
	check("delete", b.Delete(ctx, "data/x"))
	check("list", b.List(ctx, "data/", func(storage.Info) error { return nil }))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the folder was recreated")
	}
}

func TestLeftoverTempFiles(t *testing.T) {
	dir := t.TempDir()
	mustOpen(t, dir)
	sub := filepath.Join(dir, "data", "ab")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	stale, fresh := filepath.Join(sub, tmpPrefix+"old"), filepath.Join(sub, tmpPrefix+"new")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	b := mustOpen(t, dir)
	if keys := listKeys(t, b); len(keys) != 0 {
		t.Fatalf("temp files listed: %v", keys)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale temp file not cleaned")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh temp file removed")
	}
}

type cancelAfter struct {
	context.Context
	n int
}

func (c *cancelAfter) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

func TestInterruptedPut(t *testing.T) {
	dir := t.TempDir()
	b := mustOpen(t, dir)
	// Cancel after part of the object has been written.
	err := b.Put(&cancelAfter{context.Background(), 3}, "data/big", make([]byte, 4*chunkSize))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if keys := listKeys(t, b); len(keys) != 0 {
		t.Fatalf("visible after interrupted put: %v", keys)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "data")); len(entries) != 0 {
		t.Fatalf("temp file left: %v", entries)
	}
}

func TestAwkwardNames(t *testing.T) {
	ctx := context.Background()
	b := mustOpen(t, t.TempDir())
	keys := []string{"a", "a.", "con", "nul.txt", "com1/x", "...", "d./e"}
	for _, k := range keys {
		if err := b.Put(ctx, k, []byte(k)); err != nil {
			t.Fatalf("Put(%q): %v", k, err)
		}
	}
	for _, k := range keys {
		if got, err := b.Get(ctx, k, 0, -1); err != nil || string(got) != k {
			t.Errorf("Get(%q) = %q, %v", k, got, err)
		}
	}
	if got := listKeys(t, b); len(got) != len(keys) {
		t.Errorf("list: %q", got)
	}
	if err := b.Put(ctx, marker, []byte("x")); err == nil {
		t.Error("the marker can be overwritten")
	}
}
