package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"stowaway/internal/app"
	"stowaway/internal/repo"
)

func TestStatusShowsMembers(t *testing.T) {
	var out bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader(""), &out, io.Discard)
	st := &app.Status{Redundancy: app.Redundancy{Data: 2, Parity: 1}, Members: []app.Member{
		{Name: "a"}, {Name: "b", Down: "no route to host", Behind: true}, {Name: "c", Behind: true},
	}}
	c.describeStorage(st)
	for _, want := range []string{"a              ok", "not reachable: no route to host", "behind: will be repaired automatically", `"stowaway replace b"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "replace c") {
		t.Error("a destination that is only behind needs no replacement")
	}
}

func TestCheckShowsRepairsAndKeysShowDamage(t *testing.T) {
	var out bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader(""), &out, io.Discard)
	c.describe(&app.Job{Result: &repo.CheckResult{Repaired: []string{"the index was rebuilt"}}})
	if !strings.Contains(out.String(), "Repaired: the index was rebuilt") {
		t.Error(out.String())
	}
	if got := keyNote(repo.KeyInfo{Damaged: true, Current: true}); got != "DAMAGED: remove it and add a new one; in use here" {
		t.Error(got)
	}
}

func TestStatusShowsAlarm(t *testing.T) {
	var out bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader(""), &out, io.Discard)
	c.describeAlarm(nil)
	if out.Len() != 0 {
		t.Error(out.String())
	}
	c.describeAlarm(&app.Alarm{Before: "aaaa", Snapshot: "bbbb"})
	for _, want := range []string{`"stowaway diff aaaa bbbb"`, `"stowaway status --dismiss-alarm"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing:\n%s", want, out.String())
		}
	}
}

// A mirror gets one side rebuilt elsewhere; then the computer is set up anew.
func TestReplaceAndStartOver(t *testing.T) {
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	t.Setenv("CLI_TEST_PASS", "correct horse battery staple")
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := func(name string) []string {
		return []string{"--type", "local", "--name", name, "--param", "path=" + filepath.Join(t.TempDir(), name)}
	}
	setup := func(more ...string) []string {
		return append([]string{"setup", "--non-interactive", "--source", src, "--passphrase", "env:CLI_TEST_PASS",
			"--recovery-key-file", filepath.Join(t.TempDir(), "key"), "--schedule", "manual"}, more...)
	}
	must(t, exitOK, setup(slices.Concat([]string{"--split", "1+1"}, local("one"), local("two"))...)...)
	must(t, exitOK, "backup")
	must(t, exitOK, slices.Concat([]string{"replace", "two", "--yes"}, local("three"))...)
	if r := must(t, exitOK, "status"); !strings.Contains(r.out, "three") || strings.Contains(r.out, "two ") {
		t.Error(r.out)
	}
	must(t, exitOK, "status", "--dismiss-alarm")
	must(t, exitOK, setup(append(local("fresh"), "--replace")...)...)
	if r := must(t, exitOK, "status"); !strings.Contains(r.out, "fresh") || strings.Contains(r.out, "three") {
		t.Error(r.out)
	}
}

func TestNotificationTestMessage(t *testing.T) {
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	t.Setenv("CLI_TEST_PASS", "correct horse battery staple")
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer srv.Close()
	must(t, exitOK, "setup", "--non-interactive", "--type", "local", "--param", "path="+filepath.Join(t.TempDir(), "dest"), "--source", t.TempDir(),
		"--passphrase", "env:CLI_TEST_PASS", "--recovery-key-file", filepath.Join(t.TempDir(), "key"), "--schedule", "manual")
	must(t, exitOK, "config", "set", "notify.desktop", "false") // no real notifications from tests
	must(t, exitError, "config", "--test-notification")
	must(t, exitOK, "config", "set", "notify.url", srv.URL)
	must(t, exitOK, "config", "--test-notification")
	select {
	case m := <-got:
		if m == "" {
			t.Error("the message is empty")
		}
	default:
		t.Error("nothing was sent")
	}
}

func TestSetupPassesReplace(t *testing.T) {
	for _, replace := range []bool{false, true} {
		if got := (&setupOptions{replace: replace}).request(nil, nil, app.Schedule{}).Replace; got != replace {
			t.Errorf("Replace is %v, want %v", got, replace)
		}
	}
}

func TestReplaceRefusals(t *testing.T) {
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	t.Setenv("CLI_TEST_PASS", "correct horse battery staple")
	must(t, exitUsage, "replace")
	must(t, exitUsage, "replace", "local") // no terminal and no new place
	must(t, exitError, "status", "--dismiss-alarm")
	must(t, exitOK, "setup", "--non-interactive", "--type", "local", "--param", "path="+filepath.Join(t.TempDir(), "dest"), "--source", t.TempDir(),
		"--passphrase", "env:CLI_TEST_PASS", "--recovery-key-file", filepath.Join(t.TempDir(), "key"), "--schedule", "manual")
	there := []string{"--type", "local", "--param", "path=" + t.TempDir(), "--yes"}
	if r := must(t, exitUsage, append([]string{"replace", "nope"}, there...)...); !strings.Contains(r.err, "local") {
		t.Error(r.err)
	}
	if r := must(t, exitError, append([]string{"replace", "local"}, there...)...); !strings.Contains(r.err, "stowaway move") {
		t.Error(r.err)
	}
}
