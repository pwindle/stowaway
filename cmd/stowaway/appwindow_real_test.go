package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Starts the real browser of this computer, so only when asked to, as in CI.
func TestRealAppWindow(t *testing.T) {
	if os.Getenv("STOWAWAY_TEST_BROWSER") == "" {
		t.Skip("STOWAWAY_TEST_BROWSER is not set")
	}
	// Only a page that runs has no tabs or address bar to report.
	bars := make(chan string, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Log(r.URL)
		if r.URL.Path == "/bars" {
			select {
			case bars <- r.URL.RawQuery:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<script>fetch('/bars?' + (locationbar.visible ? 'some' : 'none') + (matchMedia('(display-mode: standalone)').matches ? '&standalone' : ''))</script>`))
	}))
	defer s.Close()
	if window, err := openPage(s.URL); !window || err != nil {
		t.Fatal("not in a window of its own:", err)
	}
	select {
	case got := <-bars:
		if !strings.HasPrefix(got, "none") && !strings.HasSuffix(got, "standalone") {
			t.Error("the page is in an ordinary tab")
		}
	case <-time.After(90 * time.Second):
		ps, _ := exec.Command("ps", "-axww", "-o", "args").Output()
		for line := range strings.Lines(string(ps)) {
			if strings.Contains(line, "--app=") || strings.Contains(line, "zygote") {
				t.Log(line)
			}
		}
		t.Fatal("the page did not load")
	}
}
