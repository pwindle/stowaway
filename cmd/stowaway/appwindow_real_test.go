package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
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
	if loads(45 * time.Second) {
		return
	}
	if runtime.GOOS != "darwin" {
		t.Fatal("the page did not load")
	}
	// On a Mac without a person nobody answers when Chrome asks for the keychain.
	// See whether that is what it waits for, and do without the keychain then.
	pid, _ := exec.Command("pgrep", "-o", "-f", "app="+s.URL).Output()
	stack, _ := exec.Command("sample", strings.TrimSpace(string(pid)), "1").Output()
	waits := regexp.MustCompile(`(?i)\w*(keychain|SecItem|NSAlert|runModal|Gatekeeper)\w*`).FindAllString(string(stack), 20)
	t.Logf("the browser waits in %q", waits)
	if len(waits) == 0 {
		t.Logf("%.6000s", stack)
	}
	exec.Command("pkill", "-f", "app="+s.URL).Run()
	time.Sleep(3 * time.Second)
	extraBrowserArgs = []string{"--use-mock-keychain"}
	defer func() { extraBrowserArgs = nil }()
	if !loads(45 * time.Second) {
		t.Fatal("the page did not load")
	}
}
