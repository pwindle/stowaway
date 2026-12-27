package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Starts the real browser of this computer, so only when asked to, as in CI.
func TestRealAppWindow(t *testing.T) {
	if os.Getenv("STOWAWAY_TEST_BROWSER") == "" {
		t.Skip("STOWAWAY_TEST_BROWSER is not set")
	}
	// Only a page that runs can say whether there is an address bar.
	bars := make(chan string, 9)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bars" {
			bars <- r.URL.RawQuery
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<script>fetch('/bars?' + (locationbar.visible ? 'some' : 'none') + (matchMedia('(display-mode: standalone)').matches ? '&standalone' : ''))</script>`))
	}))
	defer s.Close()
	loads := func(patience time.Duration) bool {
		if window, err := openPage(s.URL); !window || err != nil {
			t.Fatal("not in a window of its own:", err)
		}
		select {
		case got := <-bars:
			t.Log("the page says:", got)
			if !strings.HasPrefix(got, "none") && !strings.HasSuffix(got, "standalone") {
				t.Error("the page is in an ordinary tab")
			}
			return true
		case <-time.After(patience):
			return false
		}
	}
	if loads(40 * time.Second) {
		return
	}
	if runtime.GOOS != "darwin" || os.Getenv("CI") == "" {
		t.Fatal("the page did not load")
	}
	// macOS asks before it opens a downloaded program for the first time, and
	// nobody answers on a machine without a person. So see whether that is it.
	tell := func(name string, args ...string) {
		out, err := exec.Command(name, args...).CombinedOutput()
		t.Logf("%s %q: %v\n%.1500s", name, args, err, out)
	}
	const app = "/Applications/Google Chrome.app"
	stop := func() {
		exec.Command("pkill", "-f", "app="+s.URL).Run()
		time.Sleep(2 * time.Second)
	}
	tell("xattr", "-p", "com.apple.quarantine", app)
	tell("sh", "-c", "ps -axww -o pid,stat,etime,args | grep -E 'app=http|CoreServicesUIAgent' | grep -v grep")
	stop()
	tell("sudo", "-n", "xattr", "-dr", "com.apple.quarantine", app)
	if loads(40 * time.Second) {
		t.Log("only the question of macOS was in the way")
		return
	}
	stop()
	cmd := exec.Command(app+"/Contents/MacOS/Google Chrome", "--app="+s.URL, "--no-first-run", "--no-default-browser-check", "--use-mock-keychain")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case got := <-bars:
		t.Fatal("the page loads only without the open command:", got)
	case <-time.After(40 * time.Second):
		t.Fatal("the page did not load in any way")
	}
}
