package window

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The page talks to the window as static/js/host.js does.
const page = `<script>
const say = (s) => window.chrome.webview.postMessage(s);
if (location.search === '?again') { say('open file:///C:/Windows/notepad.exe'); say('open https://a:b@example.com/'); say('open https://example.com/x?y=1'); }
else { say('guard Something is lost.'); say('locked'); say('again'); }
</script>`

func TestWindow(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(page)) }))
	defer s.Close()
	home, err := os.MkdirTemp("", "stowaway-window-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { // what draws the window ends a moment later
		for i := 0; i < 50 && os.RemoveAll(home) != nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}()
	var links atomic.Int32
	opened := make(chan string, 9)
	done := make(chan error, 1)
	o := Options{Home: home, URL: s.URL, hidden: true,
		Link:    func() (string, error) { links.Add(1); return s.URL + "/?again", nil },
		Open:    func(u string) error { opened <- u; return nil },
		Browser: func() error { return errors.New("not in this test") },
	}
	go func() { done <- Show(o) }()
	select {
	case u := <-opened:
		if u != "https://example.com/x?y=1" {
			t.Errorf("opened %s", u)
		}
	case err := <-done:
		if errors.Is(err, ErrMissing) {
			t.Skip(err)
		}
		t.Fatal(err)
	case <-time.After(60 * time.Second):
		t.Fatal("the page did not say anything")
	}
	if n := links.Load(); n != 1 { // "locked" right after signing in does not count
		t.Errorf("asked for %d links", n)
	}
	if err := Show(o); err != nil { // finds the first one
		t.Error(err)
	}
	CloseFrom(filepath.Join(home, "elsewhere"))
	select {
	case <-done:
		t.Fatal("closed the window of another program")
	case <-time.After(300 * time.Millisecond):
	}
	Close(home)
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the window did not close")
	}
	// Chromium must have used the file that keeps it from trying a blank password.
	b, err := os.ReadFile(filepath.Join(home, Folder, "EBWebView", "Local State"))
	if err != nil || !strings.Contains(string(b), `"os_password_blank":false`) || !strings.Contains(string(b), "99999999999999999") {
		t.Errorf("the state of the profile: %v %d bytes", err, len(b))
	}
}
