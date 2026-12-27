package rclonestore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"stowaway/internal/storage"
	_ "stowaway/internal/storage/rclonestore"
)

// rclone says "not found" for an unplugged drive or a deleted bucket too.
func TestLostRemoteIsNotNotExist(t *testing.T) {
	cfg, dir := setup(t)
	b := open(t, cfg)
	ctx := context.Background()
	for _, k := range []string{"config", "data/a"} {
		if err := b.Put(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(filepath.Join(dir, "store"), filepath.Join(dir, "unplugged")); err != nil {
		t.Fatal(err)
	}
	_, getErr := b.Get(ctx, "data/a", 0, -1)
	_, statErr := b.Stat(ctx, "data/a")
	_, confErr := b.Stat(ctx, "config")
	for _, err := range []error{getErr, statErr, confErr} {
		if err == nil || errors.Is(err, storage.ErrNotExist) {
			t.Errorf("got %v", err)
		}
	}
	for _, p := range []string{"", "data/"} {
		if err := b.List(ctx, p, func(storage.Info) error { return nil }); err == nil {
			t.Errorf("List(%q) of a lost remote succeeded", p)
		}
	}
	if err := b.Delete(ctx, "data/a"); err == nil {
		t.Error("Delete on a lost remote succeeded")
	}
}
