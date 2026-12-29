package sftpstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"stowaway/internal/storage"
)

// A keepalive answer stuck behind queued upload data is not a dead link.
func TestLateKeepaliveWhileDataFlows(t *testing.T) {
	every, timeout := keepaliveEvery, keepaliveTimeout
	keepaliveEvery, keepaliveTimeout = 50*time.Millisecond, time.Second
	defer func() { keepaliveEvery, keepaliveTimeout = every, timeout }()
	ctx := context.Background()
	s := newServer(t)
	s.mute.Store(true)
	s.memory.Store(true) // a slow disk would be silent, too
	b := s.mustOpen(map[string]string{"connections": "1"})
	for start := time.Now(); time.Since(start) < 2500*time.Millisecond; {
		if err := b.Put(ctx, "data/a", make([]byte, 100_000)); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.logins.Load(); n != 1 {
		t.Fatalf("a working connection was replaced: %d logins", n)
	}
}

func TestLostFolderIsNotNotExist(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	b := s.mustOpen(nil)
	for _, k := range []string{"config", "data/00/a"} {
		if err := b.Put(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Stat(ctx, "config"); err != nil {
		t.Fatal(err)
	}
	outage := func(what string) {
		t.Helper()
		_, getErr := b.Get(ctx, "data/00/a", 0, -1)
		_, statErr := b.Stat(ctx, "data/00/a")
		_, confErr := b.Get(ctx, "config", 0, -1)
		for _, err := range []error{getErr, statErr, confErr} {
			if err == nil || errors.Is(err, storage.ErrNotExist) {
				t.Errorf("%s: %v", what, err)
			}
		}
		if err := b.List(ctx, "", func(storage.Info) error { return nil }); err == nil {
			t.Errorf("%s: List succeeded", what)
		}
	}
	root := filepath.Join(s.dir, "repo", "sub")
	if err := os.Rename(root, root+".gone"); err != nil {
		t.Fatal(err)
	}
	outage("folder gone")
	if err := b.Delete(ctx, "data/00/a"); err == nil {
		t.Error("Delete succeeded with the folder gone")
	}
	// An unmounted drive leaves its empty mount point behind.
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	outage("empty mount point")

	// Deleting the config ourselves is not an outage.
	os.Remove(root)
	if err := os.Rename(root+".gone", root); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, "config"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(ctx, "config", 0, -1); !errors.Is(err, storage.ErrNotExist) {
		t.Errorf("deleted config: %v", err)
	}
}

func TestDanglingLinkIsNotEmpty(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	s.memory.Store(true)
	b := s.mustOpen(map[string]string{"connections": "1", "path": "/repo"})
	if err := b.Put(ctx, "keys/a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	// data lives on a disk that is not mounted.
	if err := b.(*store).with(ctx, func(c *conn) error {
		return c.sftp.Symlink("/not-mounted", "/repo/data")
	}); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "data/", "data/00/"} {
		if err := b.List(ctx, prefix, func(storage.Info) error { return nil }); err == nil {
			t.Errorf("List(%q) succeeded past a dangling link", prefix)
		}
	}
	if _, err := b.Get(ctx, "data/00/a", 0, -1); err == nil || errors.Is(err, storage.ErrNotExist) {
		t.Errorf("Get: %v", err)
	}
}
