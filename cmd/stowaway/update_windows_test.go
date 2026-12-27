package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"stowaway/internal/server"
	"stowaway/internal/update"
)

// Real programs replace each other: an installed 1.0.0 with a running service
// becomes 2.0.0, then refuses 3.0.0, which starts but cannot run a service.
func TestUpdateForReal(t *testing.T) {
	if testing.Short() {
		t.Skip("builds three programs")
	}
	key, err := update.NewSigningKey(bytes.Repeat([]byte{7}, update.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	files := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, ok := files[r.URL.Path]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()

	root := t.TempDir()
	dir, home := filepath.Join(root, "programs"), filepath.Join(root, "home")
	os.MkdirAll(dir, 0o755)
	broken := filepath.Join(root, "broken.go")
	os.WriteFile(broken, []byte(`package main
import "os"
func main() {
	if os.Args[1] == "version" { os.Stdout.WriteString("{\"version\":\"3.0.0\"}"); return }
	os.Exit(1)
}`), 0o600)
	flags := "-s -w -X stowaway/internal/update.Feed=" + srv.URL + "/update.json -X stowaway/internal/update.Key=" + key.Public() + " -X stowaway/internal/repo.Version="
	var wg sync.WaitGroup
	for version, args := range map[string][]string{"1.0.0": {"-ldflags", flags + "1.0.0", "."}, "2.0.0": {"-ldflags", flags + "2.0.0", "."}, "3.0.0": {broken}} {
		wg.Go(func() {
			if out, err := exec.Command("go", append([]string{"build", "-o", filepath.Join(root, version+".exe")}, args...)...).CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	publish := func(version string) {
		b, err := os.ReadFile(filepath.Join(root, version+".exe"))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		feed, err := key.Sign(update.Release{Version: version, Files: map[string][]update.File{runtime.GOOS + "/" + runtime.GOARCH: {
			{Name: update.Program, URL: version + ".exe", Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}}}})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		files["/"+version+".exe"], files["/update.json"] = b, feed
		mu.Unlock()
	}
	first, _ := os.ReadFile(filepath.Join(root, "1.0.0.exe"))
	exe := filepath.Join(dir, update.Program)
	os.WriteFile(exe, first, 0o755)
	os.WriteFile(filepath.Join(dir, update.Launcher), nil, 0o755) // marks an installed copy
	env := append(os.Environ(), "STOWAWAY_HOME="+home, "STOWAWAY_SECRETS=file", "STOWAWAY_TRAY=off")
	stowaway := func(args ...string) (string, error) {
		cmd := exec.Command(exe, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	defer stowaway("stop")
	if out, err := stowaway("serve", "--background", "--addr", "127.0.0.1:0"); err != nil {
		t.Fatal(out, err)
	}
	version := func() string {
		if s := findService(context.Background(), home); s != nil {
			if st, err := s.status(context.Background()); err == nil {
				return st.Version
			}
		}
		return ""
	}
	if v := version(); v != "1.0.0" {
		t.Fatalf("version %q runs", v)
	}
	publish("2.0.0")
	if out, err := stowaway("update", "--check"); err != nil || !strings.Contains(out, "2.0.0 is available") {
		t.Fatal(out, err)
	}
	if out, err := stowaway("update"); err != nil || version() != "2.0.0" {
		t.Fatal(out, err, version())
	}

	// This time through the service, as the page and the icon do it.
	publish("3.0.0")
	call := func(method, path string) (st server.UpdateStatus, err error) {
		s := findService(context.Background(), home)
		if s == nil {
			return st, os.ErrNotExist
		}
		return st, s.call(context.Background(), method, path, &st)
	}
	if st, err := call("POST", "/api/update/check"); err != nil || st.Available != "3.0.0" || !st.CanInstall {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := call("POST", "/api/update/install"); err != nil {
		t.Fatal(err)
	}
	var st server.UpdateStatus
	for end := time.Now().Add(time.Minute); st.Failed == "" && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		st, _ = call("GET", "/api/update")
	}
	if st.Failed != "3.0.0" || st.Version != "2.0.0" || version() != "2.0.0" {
		t.Fatalf("after a broken update: %+v", st)
	}
	t.Log(st.Error)
	second, _ := os.ReadFile(filepath.Join(root, "2.0.0.exe"))
	if b, _ := os.ReadFile(exe); !bytes.Equal(b, second) {
		t.Error("the previous program is not back")
	}
	if out, err := stowaway("stop"); err != nil || version() != "" {
		t.Error(out, err)
	}
}
