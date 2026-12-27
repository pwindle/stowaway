package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/pricing"
	"stowaway/internal/repo"
)

// A service that crashed leaves server.json. Once the next one holds the lock,
// the file would send the API token to whoever has the old port now.
func TestServeRemovesStaleServerFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("STOWAWAY_HOME", home)
	path := filepath.Join(home, "server.json")
	if err := os.WriteFile(path, []byte(`{"port":7878,"pid":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, exitError, "serve", "--addr", "192.0.2.1:1") // refused after taking the lock
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("the stale server.json is still there")
	}
}

// With "serve --addr [::1]:port" the token must not go to 127.0.0.1:port, where
// another program may listen.
func TestFindServiceOnIPv6(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 here")
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	home := t.TempDir()
	t.Setenv("STOWAWAY_HOME", home)
	other, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Skip("the port is in use")
	}
	leaked := make(chan string, 100)
	fake := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get("Authorization")
		io.WriteString(w, "{}")
	})}
	go fake.Serve(other)
	defer fake.Close()

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int)
	var log bytes.Buffer
	go func() {
		done <- newCLI(ctx, strings.NewReader(""), io.Discard, &log).run([]string{"serve", "--addr", fmt.Sprintf("[::1]:%d", port)})
	}()
	var st *app.Status
	for deadline := time.Now().Add(10 * time.Second); st == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if s := findService(context.Background(), home); s != nil {
			st, _ = s.status(context.Background())
		}
	}
	stop()
	<-done
	if st == nil || st.Version != repo.Version {
		t.Errorf("the service was not found: %+v\n%s", st, log.String())
	}
	if len(leaked) > 0 {
		t.Errorf("another program was sent %q", <-leaked)
	}
}

func TestProblemsReachTheLog(t *testing.T) {
	events := make(chan app.Event, 10)
	for _, e := range []app.Event{
		{Type: "log", Data: "schedule: the configuration is damaged"},
		{Type: "log", Data: "/home/me/a: in use"},
		{Type: "status", Data: app.Status{}},
		{Type: "log", Data: "schedule: the configuration is damaged"},
		{Type: "job", Data: app.Job{Kind: app.JobBackup, State: app.JobRunning}},
		{Type: "job", Data: app.Job{Kind: app.JobBackup, State: app.JobFailed, Error: "login failed"}},
	} {
		events <- e
	}
	close(events)
	var got []string
	logProblems(events, func(format string, args ...any) { got = append(got, fmt.Sprintf(format, args...)) })
	if want := []string{"schedule: the configuration is damaged", "backup failed: login failed"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}

func TestMissingPlanSettingsAreNamed(t *testing.T) {
	cat, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	tried := 0
	for _, p := range cat.Plans {
		names := placeholders(p)
		if p.Unsupported != "" || len(names) == 0 {
			continue
		}
		tried++
		c := newCLI(context.Background(), strings.NewReader(""), io.Discard, io.Discard)
		_, err := c.buildDestinations(cat, []*destSpec{{plan: p.ID, params: map[string]string{}, secrets: map[string]string{}}})
		for _, name := range names {
			if err == nil || !strings.Contains(err.Error(), "--param "+name+"=") {
				t.Errorf("%s: %s is not asked for: %v", p.ID, name, err)
			}
		}
	}
	if tried == 0 {
		t.Error("no plan needs settings; the test is useless")
	}
}

func TestKeyInUseStays(t *testing.T) {
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	t.Setenv("CLI_TEST_PASS", "correct horse battery staple")
	must(t, exitOK, "setup", "--non-interactive", "--type", "local", "--param", "path="+filepath.Join(t.TempDir(), "dest"), "--source", t.TempDir(),
		"--passphrase", "env:CLI_TEST_PASS", "--recovery-key-file", filepath.Join(t.TempDir(), "key"), "--schedule", "manual")
	for _, k := range decode[[]repo.KeyInfo](t, must(t, exitOK, "keys", "list", "--json")) {
		if k.Current {
			must(t, exitError, "keys", "remove", k.ID, "--yes")
		}
	}
	must(t, exitOK, "backup")
}
