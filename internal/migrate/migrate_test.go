package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"stowaway/internal/storage"
)

func put(t *testing.T, b storage.Backend, key, data string) {
	t.Helper()
	if err := b.Put(context.Background(), key, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func pack(data string) string {
	sum := sha256.Sum256([]byte(data))
	h := hex.EncodeToString(sum[:])
	return "data/" + h[:2] + "/" + h
}

func source(t *testing.T) *storage.Mem {
	m := storage.NewMem()
	put(t, m, "config", "cfg")
	put(t, m, "keys/a", "key")
	put(t, m, "snapshots/s1", "snap")
	put(t, m, "index/i1", "index")
	put(t, m, pack("one"), "one")
	put(t, m, pack("two"), "two")
	put(t, m, "trash/x", "old")
	put(t, m, "locks/l", "busy")
	return m
}

func TestCopyOrderResumeAndGrowth(t *testing.T) {
	ctx := context.Background()
	src, dst := source(t), storage.NewMem()
	var (
		mu    sync.Mutex
		order []string
	)
	dst.SetHook(func(op, key string) error {
		if op != "put" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		order = append(order, key)
		if key == "keys/a" { // a backup finishes while the copy runs
			return src.Put(ctx, "snapshots/s2", []byte("late"))
		}
		return nil
	})
	res, err := Copy(ctx, src, dst, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 8 || res.Objects != 8 {
		t.Fatalf("%+v", res)
	}
	var groups []int
	for _, k := range order[:7] {
		groups = append(groups, group(k))
	}
	if !slices.IsSorted(groups) || order[6] != "config" || order[7] != "snapshots/s2" {
		t.Fatalf("order %v", order)
	}
	if _, err := dst.Stat(ctx, "locks/l"); !errors.Is(err, storage.ErrNotExist) {
		t.Fatal("locks were copied")
	}

	again, err := Copy(ctx, src, dst, Options{})
	if err != nil || again.Copied != 0 {
		t.Fatalf("%+v %v", again, err)
	}
}

func TestCopyResumesAfterFailure(t *testing.T) {
	ctx := context.Background()
	src, dst := source(t), storage.NewMem()
	boom := errors.New("connection lost")
	dst.SetHook(func(op, key string) error {
		if op == "put" && strings.HasPrefix(key, "snapshots/") {
			return boom
		}
		return nil
	})
	if _, err := Copy(ctx, src, dst, Options{}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := dst.Stat(ctx, "config"); !errors.Is(err, storage.ErrNotExist) {
		t.Fatal("a partial copy must not look like a backup")
	}
	dst.SetHook(nil)
	res, err := Copy(ctx, src, dst, Options{})
	if err != nil || res.Copied != 4 { // snapshots, keys, trash, config
		t.Fatalf("%+v %v", res, err)
	}
}

func TestCopyRefuses(t *testing.T) {
	ctx := context.Background()
	other := storage.NewMem()
	put(t, other, "config", "someone else")
	if _, err := Copy(ctx, source(t), other, Options{}); !errors.Is(err, ErrOccupied) {
		t.Fatal(err)
	}
	src := source(t)
	put(t, src, pack("two"), "rot")
	if _, err := Copy(ctx, src, storage.NewMem(), Options{}); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatal(err)
	}
}
