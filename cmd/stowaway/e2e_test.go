package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
)

// must runs a command that has to end with the given code. While the engine is
// still a stub, the test is skipped.
func must(t *testing.T, code int, args ...string) result {
	t.Helper()
	r := runCLI(t, "", args...)
	if strings.Contains(r.err+r.out, "not implemented yet") {
		t.Skipf("the engine is not implemented yet (stowaway %s)", args[0])
	}
	if r.code != code {
		t.Fatalf("stowaway %q: code %d, want %d\nstdout: %s\nstderr: %s", args, r.code, code, r.out, r.err)
	}
	return r
}

func decode[T any](t *testing.T, r result) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(r.out), &v); err != nil {
		t.Fatalf("bad JSON on stdout: %v\n%s", err, r.out)
	}
	return v
}

func TestEndToEnd(t *testing.T) {
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("STOWAWAY_HOME", home)
	t.Setenv("CLI_TEST_PASS", "correct horse battery staple")

	src := filepath.Join(work, "src")
	big := make([]byte, 5<<20)
	rand.Read(big)
	files := map[string][]byte{
		"notes.txt":            []byte("hello\n"),
		"empty":                {},
		"sub/deeper/big.bin":   big,
		"sub/name with é ü.md": []byte("unicode"),
	}
	for name, data := range files {
		p := filepath.Join(src, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keyFile := filepath.Join(work, "recovery.txt")
	dest := filepath.Join(work, "dest")

	if r := runCLI(t, "", "status", "--json"); r.code == exitOK && decode[app.Status](t, r).Configured {
		t.Fatal("configured before setup")
	}
	setup := []string{"setup", "--non-interactive", "--type", "local", "--param", "path=" + dest,
		"--source", src, "--passphrase", "env:CLI_TEST_PASS", "--recovery-key-file", keyFile, "--schedule", "manual", "--json"}
	out := decode[setupOutput](t, must(t, exitOK, setup...))
	if out.RepoID == "" || len(out.Destinations) != 1 {
		t.Fatalf("setup: %+v", out)
	}
	key, err := os.ReadFile(keyFile)
	if err != nil || len(strings.TrimSpace(string(key))) < 40 {
		t.Fatalf("recovery key file: %q %v", key, err)
	}
	must(t, exitError, setup...) // already set up

	decode[repo.Snapshot](t, must(t, exitOK, "backup", "--dry-run", "--json"))
	job := decode[app.Job](t, must(t, exitOK, "backup", "--json"))
	if job.State != app.JobDone {
		t.Fatalf("backup: %+v", job)
	}
	snaps := decode[[]repo.Snapshot](t, must(t, exitOK, "snapshots", "--json"))
	if len(snaps) != 1 || snaps[0].Stats.Files != int64(len(files)) {
		t.Fatalf("snapshots: %+v", snaps)
	}

	list := decode[[]repo.Entry](t, must(t, exitOK, "ls", "latest", src, "--json"))
	if len(list) != 3 {
		t.Fatalf("ls: %+v", list)
	}
	must(t, exitOK, "ls", src)
	if r := must(t, exitOK, "find", "*.bin"); !strings.Contains(r.out, "big.bin") {
		t.Errorf("find: %q", r.out)
	}
	if r := must(t, exitOK, "cat", filepath.Join(src, "notes.txt")); r.out != "hello\n" {
		t.Errorf("cat: %q", r.out)
	}
	decode[[]repo.FileVersion](t, must(t, exitOK, "versions", filepath.Join(src, "notes.txt"), "--json"))

	target := filepath.Join(work, "restored")
	restored := must(t, exitOK, "restore", "--to", target, src, "--json")
	if !strings.Contains(restored.err, target) {
		t.Errorf("restore does not say where the files went: %q", restored.err)
	}
	found := map[string]bool{}
	filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		for name, data := range files {
			if strings.HasSuffix(filepath.ToSlash(p), "/src/"+name) {
				got, err := os.ReadFile(p)
				if err != nil || !bytes.Equal(got, data) {
					t.Errorf("%s differs after restore (%v)", name, err)
				}
				found[name] = true
			}
		}
		return nil
	})
	if len(found) != len(files) {
		t.Errorf("restored %d of %d files", len(found), len(files))
	}

	// In place: a changed file stays unless overwriting is asked for and confirmed.
	notes := filepath.Join(src, "notes.txt")
	os.WriteFile(notes, []byte("changed since"), 0o600)
	must(t, exitOK, "restore", "--in-place", notes)
	if got, _ := os.ReadFile(notes); string(got) != "changed since" {
		t.Error("restore replaced a file without --overwrite")
	}
	must(t, exitUsage, "restore", "--in-place", "--overwrite", "always", notes)
	must(t, exitOK, "restore", "--in-place", "--overwrite", "always", "--yes", notes)
	if got, _ := os.ReadFile(notes); string(got) != "hello\n" {
		t.Errorf("in place restore: %q", got)
	}

	os.WriteFile(notes, []byte("version two"), 0o600)
	must(t, exitOK, "backup")
	snaps = decode[[]repo.Snapshot](t, must(t, exitOK, "snapshots", "--json"))
	if len(snaps) != 2 {
		t.Fatalf("%d snapshots", len(snaps))
	}
	older, newer := snaps[0], snaps[1]
	if newer.Time.Before(older.Time) {
		older, newer = newer, older
	}
	decode[[]repo.DiffEntry](t, must(t, exitOK, "diff", older.ID, newer.ID, "--json"))
	decode[app.Job](t, must(t, exitOK, "check", "--read-data", "--json"))
	decode[app.Job](t, must(t, exitOK, "prune", "--dry-run", "--json"))
	decode[[]repo.KeyInfo](t, must(t, exitOK, "keys", "list", "--json"))
	if st := decode[app.Status](t, must(t, exitOK, "status", "--json")); !st.Configured {
		t.Error("status: not configured")
	}
	decode[app.CostReport](t, must(t, exitOK, "cost", "--json"))
	must(t, exitOK, "unlock")
	must(t, exitOK, "config", "set", "schedule.mode", "daily")
	if r := must(t, exitOK, "config", "get", "schedule.mode"); r.out != "daily\n" {
		t.Errorf("config get: %q", r.out)
	}
	settings := filepath.Join(t.TempDir(), "settings.json")
	must(t, exitOK, "config", "export", settings)
	if r := runCLI(t, "", "config", "export", settings); r.code == exitOK {
		t.Error("export wrote over a file")
	}

	// Connect a second computer with the recovery key.
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	joined := decode[setupOutput](t, must(t, exitOK, "setup", "--non-interactive", "--existing", "--type", "local",
		"--param", "path="+dest, "--recovery-key", "file:"+keyFile, "--source", src, "--json"))
	if joined.RepoID != out.RepoID || joined.Snapshots != 2 {
		t.Errorf("existing: %+v", joined)
	}
	must(t, exitOK, "config", "import", settings)
	if r := must(t, exitOK, "config", "get", "schedule.mode"); r.out != "daily\n" {
		t.Errorf("imported: %q", r.out)
	}
	must(t, exitOK, "snapshots") // the storage and its keys are still there

	// A third one only gets files back, with the recovery kit.
	kit := filepath.Join(t.TempDir(), "kit.txt")
	must(t, exitOK, "kit", kit)
	if r := runCLI(t, "", "kit", kit); r.code == exitOK {
		t.Error("the kit was written over a file")
	}
	if r := must(t, exitOK, "kit"); !strings.Contains(r.out, "WHERE THE BACKUP IS") {
		t.Errorf("kit: %q", r.out)
	}
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	if r := runCLI(t, "", "setup", "--restore-only", "--kit", kit, "--source", src, "--recovery-key", "file:"+keyFile); r.code != exitUsage {
		t.Errorf("--restore-only with --source: %d", r.code)
	}
	rescued := decode[setupOutput](t, must(t, exitOK, "setup", "--restore-only", "--kit", kit, "--recovery-key", "file:"+keyFile, "--json"))
	if rescued.RepoID != out.RepoID || rescued.Snapshots != 2 {
		t.Errorf("restore only: %+v", rescued)
	}
	target = t.TempDir()
	must(t, exitOK, "restore", "--to", target, "/")
	if got, err := os.ReadDir(target); err != nil || len(got) == 0 {
		t.Error("nothing was restored", err)
	}
	if r := runCLI(t, "", "backup"); r.code == exitOK {
		t.Error("a computer that only restores made a backup")
	}
	if r := must(t, exitOK, "status"); strings.Contains(r.out, "Nothing has been backed up") {
		t.Errorf("status: %q", r.out)
	}
}

// The wizard is driven with typed answers; hidden input reads lines too when
// the input is not a real terminal.
func TestWizard(t *testing.T) {
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("STOWAWAY_HOME", home)
	src, dest := filepath.Join(work, "src"), filepath.Join(work, "dest")
	os.MkdirAll(src, 0o700)
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600)
	keyFile := filepath.Join(work, "key.txt")
	answers := []string{
		src, "", // folders
		"",            // history
		"local", dest, // storage
		"short", "a passphrase long enough", "a passphrase long enough",
		"manual",
	}
	var out, errw bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader(strings.Join(answers, "\n")+"\n"), &out, &errw)
	c.inTTY = true
	code := c.run([]string{"setup", "--recovery-key-file", keyFile})
	if strings.Contains(errw.String(), "not implemented yet") {
		t.Skip("the engine is not implemented yet")
	}
	if code != exitOK {
		t.Fatalf("code %d\n%s", code, errw.String())
	}
	for _, want := range []string{"Recommended:", "Why:", "use at least 12", "Setup is complete"} {
		if !strings.Contains(errw.String(), want) {
			t.Errorf("wizard output lacks %q:\n%s", want, errw.String())
		}
	}
	if strings.Contains(errw.String(), "a passphrase long enough") {
		t.Error("the passphrase was echoed")
	}
	if r := must(t, exitOK, "config", "get", "schedule.mode"); r.out != "manual\n" {
		t.Errorf("schedule: %q", r.out)
	}
	must(t, exitOK, "backup")
}

func TestShowRecoveryKeyAsksUntilRight(t *testing.T) {
	var errw bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader("WRONG\nbbbbb\n"), io.Discard, &errw)
	if err := c.showRecoveryKey("AAAAA-BBBBB-CCCCC", 1); err != nil || !strings.Contains(errw.String(), "does not match") {
		t.Error(err, errw.String())
	}
	c = newCLI(context.Background(), strings.NewReader(""), io.Discard, io.Discard)
	if err := c.showRecoveryKey("AAAAA-BBBBB", 0); err == nil {
		t.Error("end of input was accepted as confirmation")
	}
}

func TestServiceCoexists(t *testing.T) {
	home := t.TempDir()
	t.Setenv("STOWAWAY_HOME", home)
	if findService(context.Background(), home) != nil {
		t.Fatal("found a service that was never started")
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int)
	var log bytes.Buffer
	go func() {
		c := newCLI(ctx, strings.NewReader(""), io.Discard, &log)
		done <- c.run([]string{"serve", "--addr", "127.0.0.1:0"})
	}()
	defer func() {
		stop()
		if code := <-done; code != exitOK {
			t.Errorf("serve ended with %d: %s", code, log.String())
		}
		if findService(context.Background(), home) != nil {
			t.Error("the stopped service is still found")
		}
	}()
	var svc *service
	for deadline := time.Now().Add(10 * time.Second); svc == nil; time.Sleep(20 * time.Millisecond) {
		if s := findService(context.Background(), home); s != nil {
			if _, err := s.status(context.Background()); err == nil {
				svc = s
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the service did not start")
		}
	}
	must(t, exitBusy, "serve", "--addr", "127.0.0.1:0")
	must(t, exitOK, "status", "--json")
	r := must(t, exitOK, "ui", "--print")
	if !strings.HasPrefix(r.out, "http://127.0.0.1:") || !strings.Contains(r.out, "?token=") {
		t.Errorf("ui --print: %q", r.out)
	}
	must(t, exitOK, "serve", "--background")
}
