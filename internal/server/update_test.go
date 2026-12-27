package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeUpdater struct {
	st     UpdateStatus
	err    error
	reopen bool
}

func (f *fakeUpdater) Updates() UpdateStatus              { return f.st }
func (f *fakeUpdater) CheckUpdates(context.Context) error { return f.err }
func (f *fakeUpdater) InstallUpdate(reopen bool) error    { f.reopen = reopen; return f.err }

func TestQuitAndUpdateRoutes(t *testing.T) {
	e := newEnv(t)
	quit := make(chan struct{}, 1)
	up := &fakeUpdater{st: UpdateStatus{Version: "1.0.0", Available: "2.0.0"}}
	e.s.quit, e.s.updates = func() { quit <- struct{}{} }, up
	do := func(method, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, e.s.URL()+path, strings.NewReader("{}"))
		r.Header.Set("X-Stowaway", "1")
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		e.s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/api/quit", "/api/update/check", "/api/update/install"} {
		if w := do("POST", path, ""); w.Code != http.StatusUnauthorized {
			t.Error(path, "without signing in:", w.Code)
		}
	}
	if w := do("GET", "/api/update", e.token); !strings.Contains(w.Body.String(), `"available":"2.0.0"`) {
		t.Error(w.Body)
	}
	if w := do("POST", "/api/update/install", e.token); w.Code != 200 || !up.reopen {
		t.Error(w.Code, w.Body)
	}
	up.err = errors.New("no network")
	if w := do("POST", "/api/update/check", e.token); w.Code != 400 || !strings.Contains(w.Body.String(), "no network") {
		t.Error(w.Code, w.Body)
	}
	if e.s.Watched() {
		t.Error("nobody has the page open")
	}
	cookie, _, _ := e.s.auth.redeem(e.s.auth.newLoginToken(time.Minute))
	if cookie == "" || !e.s.Watched() {
		t.Error("somebody has the page open")
	}
	if w := do("POST", "/api/quit", e.token); w.Code != 200 {
		t.Error(w.Code)
	}
	select {
	case <-quit:
	case <-time.After(5 * time.Second):
		t.Error("it did not quit")
	}
}

// The page itself must not be able to end the service.
func TestQuitNeedsToken(t *testing.T) {
	e := newEnv(t)
	e.s.quit = func() { t.Error("quit") }
	cookie, key, _ := e.s.auth.redeem(e.s.auth.newLoginToken(time.Minute))
	r := httptest.NewRequest("POST", e.s.URL()+"/api/quit", strings.NewReader("{}"))
	r.Header.Set("X-Stowaway", "1")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(keyHeader, key)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Error(w.Code, w.Body)
	}
	time.Sleep(150 * time.Millisecond)
}
