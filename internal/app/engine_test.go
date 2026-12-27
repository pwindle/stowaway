package app

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stowaway/internal/repo"
)

// restored restores the latest backup and compares it with the originals.
func restored(t *testing.T, a *App, files map[string][]byte) {
	t.Helper()
	target := t.TempDir()
	j := finished(t, a, JobDone)(a.StartRestore(repo.RestoreOptions{SnapshotID: "latest", Target: target}))
	found := map[string][]byte{}
	filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			rel := filepath.ToSlash(p)
			_, rel, _ = strings.Cut(rel, "/docs/")
			found[rel] = b
		}
		return nil
	})
	for name, want := range files {
		if !bytes.Equal(found[name], want) {
			t.Fatalf("%s differs after restore (%s)", name, j.Summary)
		}
	}
}

func objects(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestSetupBackupRestore(t *testing.T) {
	ctx := context.Background()
	src, files := sources(t)
	dest := filepath.Join(t.TempDir(), "disk")
	a := newApp(t, t.TempDir())
	a.secrets.ring = &fakeRing{}

	if exists, err := a.TestDestination(ctx, local("disk", dest)); err != nil || exists {
		t.Fatal(exists, err)
	}
	res := setup(t, a, src, Redundancy{}, local("disk", dest))
	if res.RecoveryKey == "" || res.RepoID == "" {
		t.Fatalf("%+v", res)
	}
	cfg, err := os.ReadFile(filepath.Join(a.Home(), configFile))
	if err != nil || bytes.Contains(cfg, []byte("horse")) {
		t.Fatal("passphrase in the configuration", err)
	}
	for _, v := range a.secrets.ring.(*fakeRing).m {
		if strings.Contains(v, "horse") {
			t.Fatal("passphrase stored")
		}
	}

	j := finished(t, a, JobDone)(a.StartBackup("user", false))
	if j.SnapshotID == "" || !strings.HasPrefix(j.Summary, "Backed up 2 new files") {
		t.Fatal(j.Summary)
	}
	s, err := a.Status(ctx)
	if err != nil || !s.Healthy || s.LastBackup == nil || s.Stats == nil || s.NextBackup.IsZero() {
		t.Fatalf("%+v %v", s, err)
	}
	restored(t, a, files)
	finished(t, a, JobDone)(a.StartCheck("user", sampleCheck(a.Config())))
	finished(t, a, JobDone)(a.StartPrune("user", true))
	finished(t, a, JobDone)(a.StartPrune("user", false))
	if s, _ := a.Status(ctx); s.LastVerified.IsZero() {
		t.Fatal("check not recorded")
	}
	if rep, err := a.Cost(ctx); err != nil || len(rep.UnknownPricing) != 1 || rep.StoredGB <= 0 {
		t.Fatal(rep, err)
	}
	if _, err := a.StartHeal(false); err == nil {
		t.Fatal("heal needs two destinations")
	}
	if _, err := a.StartMove([]DestinationInput{local("same", dest)}, Redundancy{}); err == nil {
		t.Fatal("moved onto itself")
	}

	// A second computer connects with the recovery key.
	b := newApp(t, t.TempDir())
	req := SetupRequest{Destinations: []DestinationInput{local("disk", dest)}, Passphrase: passphrase, Sources: []string{src}}
	if _, err := b.Setup(ctx, req); !errors.Is(err, repo.ErrExists) {
		t.Fatal(err)
	}
	req.Existing, req.Passphrase, req.RecoveryKey = true, "", res.RecoveryKey
	got, err := b.Setup(ctx, req)
	if err != nil || got.Snapshots != 1 || got.RecoveryKey != "" || got.RepoID != res.RepoID {
		t.Fatal(got, err)
	}
	restored(t, b, files)

	// An unplugged drive is not quietly recreated.
	if err := os.Rename(dest, dest+".away"); err != nil {
		t.Fatal(err)
	}
	finished(t, b, JobFailed)(b.StartBackup("user", false))
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("folder recreated")
	}
	if s, _ := b.Status(ctx); !strings.Contains(strings.Join(s.Problems, " "), `"disk" is not working`) {
		t.Fatal(s.Problems)
	}
	if err := os.Rename(dest+".away", dest); err != nil {
		t.Fatal(err)
	}
	finished(t, b, JobDone)(b.StartBackup("user", false))
}

func TestSetupFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	src, _ := sources(t)
	dest := filepath.Join(t.TempDir(), "disk")
	a := newApp(t, t.TempDir())
	ring := &fakeRing{failSet: func(u string) error {
		if strings.Contains(u, deviceName) {
			return errors.New("keychain locked")
		}
		return nil
	}}
	a.secrets.ring = ring
	req := SetupRequest{Destinations: []DestinationInput{local("disk", dest)}, Passphrase: passphrase, Sources: []string{src}}
	if _, err := a.Setup(ctx, req); err == nil || !strings.Contains(err.Error(), "keychain locked") {
		t.Fatal(err)
	}
	if a.Configured() || len(ring.m) != 0 {
		t.Fatal("half configured", ring.m)
	}
	if left := objects(t, dest); len(left) != 0 {
		t.Fatal("left at the destination:", left)
	}
	ring.failSet = nil
	if _, err := a.Setup(ctx, req); err != nil {
		t.Fatal("second attempt:", err)
	}

	// A destination that cannot be reached stops setup before anything is written.
	b := newApp(t, t.TempDir())
	first := filepath.Join(t.TempDir(), "one")
	req = SetupRequest{
		Destinations: []DestinationInput{local("one", first), local("two", filepath.Join(first, "no", "such"))},
		Redundancy:   Redundancy{Data: 1, Parity: 1}, Passphrase: passphrase, Sources: []string{src},
	}
	if _, err := b.Setup(ctx, req); err == nil || b.Configured() {
		t.Fatal("should fail")
	}
	if left := objects(t, first); len(left) != 0 {
		t.Fatal(left)
	}
}

func TestMove(t *testing.T) {
	ctx := context.Background()
	src, files := sources(t)
	root := t.TempDir()
	old := filepath.Join(root, "old")
	a := newApp(t, t.TempDir())
	setup(t, a, src, Redundancy{}, local("disk", old))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	before := len(objects(t, old))

	// To a mirrored pair, then back to a single one.
	j := finished(t, a, JobDone)(a.StartMove(
		[]DestinationInput{local("disk", filepath.Join(root, "new1")), local("two", filepath.Join(root, "new2"))},
		Redundancy{Data: 1, Parity: 1}))
	if !strings.Contains(j.Summary, "not deleted") || len(a.Config().Destinations) != 2 {
		t.Fatal(j.Summary)
	}
	if len(objects(t, old)) < before {
		t.Fatal("the old copy was touched")
	}
	restored(t, a, files)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartMove([]DestinationInput{local("third", filepath.Join(root, "third"))}, Redundancy{}))
	restored(t, a, files)
	if s, _ := a.Status(ctx); s.Redundancy.Parity != 0 || s.Destinations[0] != "third" {
		t.Fatal(s.Destinations)
	}
}

func TestRedundantSetWithOneMemberLost(t *testing.T) {
	ctx := context.Background()
	for _, r := range []Redundancy{{Data: 1, Parity: 1}, {Data: 2, Parity: 1}} {
		src, files := sources(t)
		root := t.TempDir()
		var dests []DestinationInput
		for _, n := range []string{"a", "b", "c"}[:r.Data+r.Parity] {
			dests = append(dests, local(n, filepath.Join(root, n)))
		}
		a := newApp(t, t.TempDir())
		setup(t, a, src, r, dests...)
		finished(t, a, JobDone)(a.StartBackup("user", false))

		if err := os.RemoveAll(filepath.Join(root, "a")); err != nil {
			t.Fatal(err)
		}
		a.Close()
		b := newApp(t, a.Home())
		restored(t, b, files)
		s, err := b.Status(ctx)
		if err != nil || s.Healthy || !strings.Contains(strings.Join(s.Problems, " "), `"a" is not working`) {
			t.Fatal(s.Problems, err)
		}

		// Heal onto an empty folder in place of the lost one.
		finished(t, b, JobDone)(b.StartHeal(false))
		if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
			t.Fatal(err)
		}
		c := newApp(t, a.Home())
		restored(t, c, files)
	}
}

func TestMoveAwayFromALostProvider(t *testing.T) {
	src, files := sources(t)
	root := t.TempDir()
	a := newApp(t, t.TempDir())
	setup(t, a, src, Redundancy{Data: 1, Parity: 1},
		local("a", filepath.Join(root, "a")), local("b", filepath.Join(root, "b")))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	a.retire()
	// A mirror cannot be written to with a member gone, and says so.
	finished(t, a, JobFailed)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartMove([]DestinationInput{local("c", filepath.Join(root, "c"))}, Redundancy{}))
	restored(t, a, files)
	finished(t, a, JobDone)(a.StartBackup("user", false))
}
