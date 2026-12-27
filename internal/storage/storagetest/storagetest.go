// Package storagetest is the conformance suite for storage.Backend. Every
// provider must pass it; the engine relies on exactly what it checks.
package storagetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"stowaway/internal/storage"
)

// Run checks that b, which must be empty, meets the Backend contract.
func Run(t *testing.T, b storage.Backend) {
	t.Helper()
	ctx := context.Background()

	put := func(t *testing.T, key string, data []byte) {
		t.Helper()
		if err := b.Put(ctx, key, data); err != nil {
			t.Fatalf("Put(%s): %v", key, err)
		}
	}
	list := func(t *testing.T, prefix string) []string {
		t.Helper()
		var keys []string
		if err := b.List(ctx, prefix, func(i storage.Info) error {
			keys = append(keys, i.Key)
			return nil
		}); err != nil {
			t.Fatalf("List(%q): %v", prefix, err)
		}
		sort.Strings(keys)
		return keys
	}

	t.Run("EmptyList", func(t *testing.T) {
		if got := list(t, ""); len(got) != 0 {
			t.Fatalf("backend not empty: %v", got)
		}
		if got := list(t, "nothing/here/"); len(got) != 0 {
			t.Fatalf("listing a missing prefix: %v", got)
		}
	})

	t.Run("Missing", func(t *testing.T) {
		if _, err := b.Get(ctx, "data/missing", 0, -1); !errors.Is(err, storage.ErrNotExist) {
			t.Errorf("Get missing: got %v, want ErrNotExist", err)
		}
		if _, err := b.Get(ctx, "data/missing", 5, 10); !errors.Is(err, storage.ErrNotExist) {
			t.Errorf("ranged Get missing: got %v, want ErrNotExist", err)
		}
		if _, err := b.Stat(ctx, "data/missing"); !errors.Is(err, storage.ErrNotExist) {
			t.Errorf("Stat missing: got %v, want ErrNotExist", err)
		}
		if err := b.Delete(ctx, "data/missing"); err != nil {
			t.Errorf("Delete missing: %v", err)
		}
	})

	t.Run("RoundTripAndRanges", func(t *testing.T) {
		for _, size := range []int{0, 1, 1000, 1 << 20, 6<<20 + 17} {
			key := fmt.Sprintf("data/ab/size-%d", size)
			data := make([]byte, size)
			rand.Read(data)
			orig := bytes.Clone(data)
			put(t, key, data)
			if !bytes.Equal(data, orig) {
				t.Fatalf("Put modified its input")
			}
			got, err := b.Get(ctx, key, 0, -1)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("size %d: Get returned %d bytes, err %v", size, len(got), err)
			}
			info, err := b.Stat(ctx, key)
			if err != nil || info.Size != int64(size) || info.Key != key {
				t.Fatalf("size %d: Stat = %+v, %v", size, info, err)
			}
			if size >= 1000 {
				for _, r := range [][2]int64{{0, 1}, {10, 100}, {int64(size) - 1, 1}, {int64(size) - 100, -1}, {500, 0}} {
					got, err := b.Get(ctx, key, r[0], r[1])
					end := r[0] + r[1]
					if r[1] < 0 {
						end = int64(size)
					}
					if err != nil || !bytes.Equal(got, data[r[0]:end]) {
						t.Fatalf("size %d range %v: got %d bytes, err %v", size, r, len(got), err)
					}
				}
			}
			for _, r := range [][2]int64{{0, int64(size) + 1}, {int64(size) + 1, 1}, {int64(size), 1}, {-1, 1}} {
				if got, err := b.Get(ctx, key, r[0], r[1]); err == nil {
					t.Fatalf("size %d: out-of-bounds range %v returned %d bytes and no error", size, r, len(got))
				}
			}
			if err := b.Delete(ctx, key); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Stat(ctx, key); !errors.Is(err, storage.ErrNotExist) {
				t.Fatalf("Stat after Delete: %v", err)
			}
		}
	})

	t.Run("Overwrite", func(t *testing.T) {
		put(t, "locks/x", []byte("first, longer value"))
		put(t, "locks/x", []byte("second"))
		got, err := b.Get(ctx, "locks/x", 0, -1)
		if err != nil || string(got) != "second" {
			t.Fatalf("after overwrite: %q, %v", got, err)
		}
		if got := list(t, "locks/"); len(got) != 1 {
			t.Fatalf("list after overwrite: %v", got)
		}
		if err := b.Delete(ctx, "locks/x"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ListPrefix", func(t *testing.T) {
		keys := []string{"config", "data/00/a", "data/00/b", "data/ff/c", "data-other/x", "snapshots/s1"}
		for _, k := range keys {
			put(t, k, []byte(k))
		}
		if got := list(t, ""); strings.Join(got, ",") != "config,data-other/x,data/00/a,data/00/b,data/ff/c,snapshots/s1" {
			t.Errorf("full list: %v", got)
		}
		if got := list(t, "data/"); strings.Join(got, ",") != "data/00/a,data/00/b,data/ff/c" {
			t.Errorf("data/ list: %v", got)
		}
		if got := list(t, "data/0"); strings.Join(got, ",") != "data/00/a,data/00/b" {
			t.Errorf("a prefix may end mid-name: %v", got)
		}
		stop := errors.New("stop")
		n := 0
		if err := b.List(ctx, "", func(storage.Info) error { n++; return stop }); !errors.Is(err, stop) || n != 1 {
			t.Errorf("List must stop on fn error: n=%d err=%v", n, err)
		}
		if err := b.List(ctx, "data/00/", func(i storage.Info) error {
			if i.Size != int64(len(i.Key)) {
				return fmt.Errorf("%s: size %d", i.Key, i.Size)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
		for _, k := range keys {
			if err := b.Delete(ctx, k); err != nil {
				t.Fatal(err)
			}
		}
		if got := list(t, ""); len(got) != 0 {
			t.Errorf("not empty after deletes: %v", got)
		}
	})

	t.Run("InvalidKeys", func(t *testing.T) {
		for _, k := range []string{"", "/abs", "../escape", "a/../../b", "a//b", "UPPER", "a\\b", "c:evil", "trail/"} {
			if err := b.Put(ctx, k, []byte("x")); err == nil {
				t.Errorf("Put accepted invalid key %q", k)
			}
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make(chan error, 200)
		for i := 0; i < 24; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				key := fmt.Sprintf("data/%02x/obj-%d", i, i)
				data := bytes.Repeat([]byte{byte(i)}, 50_000+i)
				if err := b.Put(ctx, key, data); err != nil {
					errs <- err
					return
				}
				got, err := b.Get(ctx, key, 0, -1)
				if err != nil || !bytes.Equal(got, data) {
					errs <- fmt.Errorf("%s: %d bytes, %v", key, len(got), err)
				}
			}()
		}
		wg.Wait()
		if got := list(t, "data/"); len(got) != 24 {
			t.Errorf("want 24 objects, got %d", len(got))
		}
		for i := 0; i < 24; i++ {
			if err := b.Delete(ctx, fmt.Sprintf("data/%02x/obj-%d", i, i)); err != nil {
				t.Error(err)
			}
		}
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	t.Run("Cancelled", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.Put(cctx, "data/zz/cancelled", []byte("x")); err == nil {
			t.Error("Put with a cancelled context succeeded")
		}
	})
}
