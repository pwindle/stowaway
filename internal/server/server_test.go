package server

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
	"stowaway/internal/storage/sftpstore"
)

type env struct {
	t     *testing.T
	f     *fake
	s     *Server
	token string // API token
	logs  []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, f: newFake()}
	home := t.TempDir()
	s, err := New(e.f, Options{
		Addr: "127.0.0.1:0",
		Home: home,
		UI: fstest.MapFS{
			"index.html": {Data: []byte("<!doctype html>hello")},
			"js/app.js":  {Data: []byte("1")},
		},
		Logf: func(format string, args ...any) { e.logs = append(e.logs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	b, err := os.ReadFile(filepath.Join(home, "api-token"))
	if err != nil {
		t.Fatal(err)
	}
	e.s, e.token = s, string(b)
	return e
}

func (e *env) host() string { return "127.0.0.1:" + strconv.Itoa(e.s.port) }

// request builds a request that passes every check but authentication.
func (e *env) request(method, target, body string) *http.Request {
	r := httptest.NewRequest(method, "http://"+e.host()+target, strings.NewReader(body))
	if method != "GET" && method != "HEAD" {
		r.Header.Set("X-Stowaway", "1")
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func (e *env) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	return w
}

// do sends a request authenticated by the API token.
func (e *env) do(method, target, body string) *httptest.ResponseRecorder {
	r := e.request(method, target, body)
	r.Header.Set("Authorization", "Bearer "+e.token)
	return e.serve(r)
}

// browser is a signed-in browser: both halves of its session.
type browser struct {
	cookie *http.Cookie
	key    string
}

func (b browser) sign(r *http.Request) *http.Request {
	r.AddCookie(b.cookie)
	r.Header.Set("X-Stowaway-Key", b.key)
	return r
}

func (e *env) login() browser {
	e.t.Helper()
	u, _ := url.Parse(e.s.LoginURL())
	w := e.serve(e.request("GET", "/?"+u.RawQuery, ""))
	key, ok := strings.CutPrefix(w.Header().Get("Location"), "/#key=")
	if w.Code != http.StatusSeeOther || !ok || len(key) != 64 {
		e.t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	c := w.Result().Cookies()
	if len(c) != 1 {
		e.t.Fatalf("cookies: %v", c)
	}
	return browser{c[0], key}
}

func expect(t *testing.T, w *httptest.ResponseRecorder, status int, code string) errorBody {
	t.Helper()
	var b errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if w.Code != status || b.Code != code {
		t.Fatalf("got %d %q, want %d %q: %s", w.Code, b.Code, status, code, w.Body)
	}
	return b
}

func TestRoutes(t *testing.T) {
	e := newEnv(t)
	abs := t.TempDir()
	abs2, _ := json.Marshal(abs)
	for _, c := range []struct{ method, path, body, call, want string }{
		{"GET", "/api/status", "", "Status", `"version":"test"`},
		{"GET", "/api/config", "", "", `"name":"hetzner"`},
		{"PUT", "/api/config", `{"sources":["/a"]}`, "UpdateConfig", `"sources":["/a"]`},
		{"GET", "/api/storage-types", "", "", `[`},
		{"GET", "/api/suggest", "", "", `"sources":["/home/x"]`},
		{"GET", "/api/fs?path=" + url.QueryEscape(abs), "", "", `"entries":[]`},
		{"GET", "/api/fs", "", "", `"entries":[`},
		{"POST", "/api/recommend", `{"size_gb":5}`, "Recommend", `"size_gb":5`},
		{"POST", "/api/scan", `{"sources":["/a"]}`, "Scan", `{`},
		{"GET", "/api/suggest", "", "", `"backup_apps":[{"id":"backblaze","name":"Backblaze","logs":true}]`},
		{"GET", "/api/suggest", "", "", `"id":"games"`},
		{"GET", "/api/suggest", "", "", `"default_history":"long"`},
		{"POST", "/api/usage", `{"sources":["/a"],"excludes":["group:games"]}`, "Usage", `"folders":[]`},
		{"GET", "/api/backup-apps/backblaze", "", "", `"sources":["C:\\"]`},
		{"GET", "/api/backup-apps/backblaze/progress", "", "", `"total":2`},
		{"POST", "/api/passphrase", `{"entropy":"abc"}`, "", `"passphrase":"`},
		{"POST", "/api/backup-apps/backblaze/history", `{"sources":["/a"],"excludes":["*.iso"]}`, "BackupAppHistory backblaze /a *.iso", `"old_versions":[1]`},
		{"POST", "/api/copies", `{"name":"usb","type":"local","params":{"path":"/mnt/usb"}}`, "AddCopy", `{"ok":true}`},
		{"DELETE", "/api/copies/usb%20disk", "", "RemoveCopy", `{"ok":true}`},
		{"POST", "/api/copies/sync", `{"name":"usb","verify":true}`, "start copy", `"kind":"copy"`},
		{"POST", "/api/test-destination", `{"name":"x","type":"s3","secrets":{"k":"v"}}`, "TestDestination", `{"ok":true,"exists":true}`},
		{"POST", "/api/setup", `{"passphrase":"p"}`, "Setup", `"repo_id":"r1"`},
		{"PUT", "/api/destinations/hetzner/secrets", `{"secrets":{"a":"b"}}`, "UpdateSecrets", `{"ok":true}`},
		{"GET", "/api/cost", "", "Cost", `"stored_gb"`},
		{"GET", "/api/jobs", "", "", `[]`},
		{"GET", "/api/jobs/j1", "", "", `"id":"j1"`},
		{"POST", "/api/jobs/j1/cancel", "", "Cancel", `{"ok":true}`},
		{"POST", "/api/backup", `{"force":false}`, "start backup", `"kind":"backup"`},
		{"POST", "/api/restore", `{"snapshot_id":"latest","target":` + string(abs2) + `}`, "start restore", `"kind":"restore"`},
		{"POST", "/api/check", `{"read_data":true,"sample_mb":256}`, "start check", `"kind":"check"`},
		{"POST", "/api/prune", `{"dry_run":false}`, "start prune", `"kind":"prune"`},
		{"POST", "/api/heal", `{"verify":false}`, "start heal", `"kind":"heal"`},
		{"POST", "/api/move", `{"destinations":[],"redundancy":{"data":1,"parity":0}}`, "start move", `"kind":"move"`},
		{"POST", "/api/replace", `{"name":"hetzner","with":{"name":"b","type":"s3","secrets":{"k":"v"}}}`, "start replace", `"kind":"replace"`},
		{"POST", "/api/alarm/dismiss", `{}`, "DismissAlarm", `{"ok":true}`},
		{"POST", "/api/vanished/dismiss", `{}`, "DismissVanished", `{"ok":true}`},
		{"POST", "/api/copies/adopt", `{"name":"usb"}`, "start adopt usb", `"kind":"adopt usb"`},
		{"POST", "/api/copies/let-go", `{"name":"usb"}`, "LetGo usb", `{"ok":true}`},
		{"POST", "/api/retention/preview", `{"last":7}`, "PreviewRetention", `"keep":7`},
		{"GET", "/api/history/usage", "", "HistoryUsage", `"old_bytes":7`},
		{"POST", "/api/history/strip/preview", `{"excludes":["*.iso","b/"]}`, "PreviewStrip *.iso b/", `"undo_days":7`},
		{"POST", "/api/history/strip", `{"excludes":["*.iso"]}`, "start strip *.iso", `"kind":"strip *.iso"`},
		{"GET", "/api/snapshots/removed", "", "RemovedSnapshots", `[]`},
		{"POST", "/api/snapshots/restore", `{"ids":["a","b"]}`, "RestoreRemoved a b", `{"ok":true}`},
		{"POST", "/api/snapshots/abc/pin", `{"on":true}`, "Pin abc true", `{"ok":true}`},
		{"POST", "/api/notify/test", `{"desktop":true,"url":"https://ntfy.sh/x"}`, "TestNotify", `{"ok":true}`},
		{"POST", "/api/pause", `{"paused":true}`, "SetPaused", `{"ok":true}`},
		{"GET", "/api/autostart", "", "Autostart", `{"enabled":true}`},
		{"PUT", "/api/autostart", `{"enabled":false}`, "SetAutostart", `{"enabled":false}`},
		{"GET", "/api/snapshots", "", "Snapshots", `"id":"abcdef123456"`},
		{"DELETE", "/api/snapshots/abcdef123456", "", "RemoveSnapshots", `{"ok":true}`},
		{"GET", "/api/snapshots/latest/ls?path=/C", "", "", `"name":"docs"`},
		{"GET", "/api/snapshots/latest/search?q=a", "", "Search", `[]`},
		{"GET", "/api/snapshots/latest/file?path=/C/docs/a.txt", "", "", `0123456789`},
		{"GET", "/api/snapshots/latest/zip?path=/C/docs", "", "", "PK"},
		{"GET", "/api/snapshots/latest/diff?with=abc", "", "Diff", `[]`},
		{"GET", "/api/versions?path=/C/other.txt", "", "Versions", `[]`},
		{"GET", "/api/keys", "", "Keys", `[]`},
		{"POST", "/api/keys", `{"kind":"passphrase","label":"l","passphrase":"correct horse battery staple zebra"}`, "AddPassphrase", `"id":"k1"`},
		{"POST", "/api/keys", `{"kind":"recovery"}`, "AddRecoveryKey", `"recovery_key":"REC-KEY"`},
		{"DELETE", "/api/keys/k1", "", "RemoveKey", `{"ok":true}`},
		{"POST", "/api/login-link", "", "", `?token=`},
	} {
		w := e.do(c.method, c.path, c.body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %s: %d %.200s (want %s)", c.method, c.path, w.Code, w.Body, c.want)
		}
		if c.call != "" && !e.f.called(c.call) {
			t.Errorf("%s %s: did not call %s", c.method, c.path, c.call)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: cacheable", c.method, c.path)
		}
	}
	if e.f.check.SampleBytes != 256<<20 || !e.f.check.ReadData || e.f.restore.Target != abs {
		t.Errorf("options: %+v %+v", e.f.check, e.f.restore)
	}
	if e.f.replaced != "hetzner" || e.f.notify.URL != "https://ntfy.sh/x" || !e.f.notify.Desktop {
		t.Errorf("options: %q %+v", e.f.replaced, e.f.notify)
	}
	e.do("DELETE", "/api/copies/usb%20disk", "")
	if e.f.from != "usb disk" {
		t.Errorf("removed copy %q", e.f.from)
	}
	e.do("POST", "/api/restore", `{"snapshot_id":"latest","from":"usb"}`)
	if e.f.from != "usb" {
		t.Errorf("restored from %q", e.f.from)
	}
	e.f.noBackblaze = true
	if w := e.do("GET", "/api/backup-apps/backblaze", ""); w.Code != 404 || !strings.Contains(w.Body.String(), "not_found") {
		t.Errorf("without Backblaze: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "/api/suggest", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"backup_apps":[]`) {
		t.Errorf("without Backblaze: %d %s", w.Code, w.Body)
	}
	e.do("POST", "/api/setup", `{"replace":true}`)
	if !e.f.setup.Replace {
		t.Error("replace did not reach Setup")
	}
}

func TestBadRequests(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/backup", `{"forse":true}`},
		{"POST", "/api/backup", `{`},
		{"POST", "/api/backup", ``},
		{"POST", "/api/backup", `null`},
		{"POST", "/api/backup", `{} {}`},
		{"POST", "/api/pause", `{}`},
		{"POST", "/api/replace", `{"with":{}}`},
		{"POST", "/api/restore", `{"snapshot_id":"latest","target":"relative/dir"}`},
		{"POST", "/api/restore", `{"snapshot_id":"latest","overwrite":"yes"}`},
		{"POST", "/api/keys", `{"kind":"device"}`},
		{"POST", "/api/keys", `{"kind":"passphrase","passphrase":"a"}`},
		{"GET", "/api/snapshots/latest/file", ""},
		{"GET", "/api/snapshots/latest/zip?path=relative", ""},
		{"GET", "/api/fs?path=relative", ""},
		{"DELETE", "/api/snapshots/abc", ""},
	} {
		if w := e.do(c.method, c.path, c.body); w.Code != 400 {
			t.Errorf("%s %s %s: %d %s", c.method, c.path, c.body, w.Code, w.Body)
		}
	}
	if e.f.called("RemoveSnapshots") || e.f.called("start restore") || e.f.called("start backup") {
		t.Error("a bad request had an effect")
	}
	expect(t, e.do("GET", "/api/nothing", ""), 404, "not_found")
	expect(t, e.do("GET", "/api/jobs/zz", ""), 404, "not_found")
	expect(t, e.do("GET", "/api/snapshots/latest/zip?path=/nope", ""), 404, "not_found")
	expect(t, e.do("PUT", "/api/destinations/nope/secrets", `{"secrets":{}}`), 404, "not_found")
}

func TestAppendOnly(t *testing.T) {
	e := newEnv(t)
	e.f.cfg.AppendOnly = true
	expect(t, e.do("DELETE", "/api/snapshots/abcdef123456", ""), 403, "bad_request")
	if e.f.called("RemoveSnapshots") {
		t.Fatal("deleted")
	}
}

func TestErrorMapping(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{app.ErrBusy, 409, "busy"},
		{app.ErrNotConfigured, 409, "not_configured"},
		{fmt.Errorf("x: %w", repo.ErrNotFound), 404, "not_found"},
		{&repo.LockedError{Host: "h"}, 409, "locked"},
		{fmt.Errorf("x: %w", &sftpstore.UnknownHostKeyError{Host: "h:22", Fingerprint: "SHA256:abc"}), 409, "host_key"},
		{fmt.Errorf("boom"), 500, "internal"},
	} {
		e.f.err = c.err
		b := expect(t, e.do("GET", "/api/status", ""), c.status, c.code)
		if c.code == "host_key" && (b.Host != "h:22" || b.Fingerprint != "SHA256:abc") {
			t.Errorf("host key: %+v", b)
		}
	}
}

func TestErrorsDoNotLeakSecrets(t *testing.T) {
	e := newEnv(t)
	e.f.err = fmt.Errorf("dial https://bob:hunter2@host/x?X-Amz-Signature=deadbeef: password=zzz1 rejected S3CRETVALUE and MYPASSPHRASE")
	for _, w := range []*httptest.ResponseRecorder{
		e.do("POST", "/api/test-destination", `{"type":"s3","secrets":{"key":"S3CRETVALUE"},"params":{}}`),
		e.do("POST", "/api/setup", `{"passphrase":"MYPASSPHRASE","destinations":[{"secrets":{"key":"S3CRETVALUE"}}]}`),
		e.do("POST", "/api/replace", `{"name":"a","with":{"secrets":{"key":"S3CRETVALUE"}}}`),
		e.do("POST", "/api/notify/test", `{"url":"S3CRETVALUE"}`),
	} {
		b := expect(t, w, 500, "internal")
		for _, secret := range []string{"hunter2", "deadbeef", "zzz1", "S3CRETVALUE"} {
			if strings.Contains(b.Error, secret) || strings.Contains(strings.Join(e.logs, "\n"), secret) {
				t.Errorf("%s leaked: %s %v", secret, b.Error, e.logs)
			}
		}
	}
}

// Every route, including unknown ones, needs authentication.
func TestAuthentication(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/api", "/api/", "/api/status", "/api/events", "/api/snapshots/latest/file?path=/C/other.txt", "/api/fs", "/api/x/../status", "/api//status"} {
		expect(t, e.serve(e.request("GET", p, "")), 401, "unauthorized")
	}
	expect(t, e.serve(e.request("POST", "/api/backup", "{}")), 401, "unauthorized")
	// Without the API prefix after cleaning, there is only the UI.
	for _, p := range []string{"//api/status", "/x/../api/status"} {
		if w := e.serve(e.request("GET", p, "")); w.Code != 404 {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	for _, h := range []string{"Bearer " + strings.Repeat("0", 64), "Bearer ", "Basic " + e.token, e.token} {
		r := e.request("GET", "/api/status", "")
		r.Header.Set("Authorization", h)
		expect(t, e.serve(r), 401, "unauthorized")
	}
	r := e.request("GET", "/api/status", "")
	r.AddCookie(&http.Cookie{Name: "stowaway_session", Value: "forged"})
	expect(t, e.serve(r), 401, "unauthorized")
	if e.f.called("Status") || e.f.called("start backup") || e.f.subs() != 0 {
		t.Fatal("reached the service")
	}
}

func TestSession(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.s.auth.now = func() time.Time { return now }
	b := e.login()
	c := b.cookie
	if b.key == c.Value {
		t.Fatal("the key repeats the cookie")
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || len(c.Value) != 64 {
		t.Fatalf("cookie: %+v", c)
	}
	get := func() int {
		r := e.request("GET", "/api/status", "")
		r.AddCookie(&http.Cookie{Name: c.Name, Value: "other-port"})
		return e.serve(b.sign(r)).Code
	}
	if get() != 200 {
		t.Fatal("session refused")
	}
	// A session cannot mint login links.
	r := b.sign(e.request("POST", "/api/login-link", ""))
	expect(t, e.serve(r), 403, "unauthorized")

	now = now.Add(sessionIdle - time.Second)
	if get() != 200 {
		t.Fatal("expired early")
	}
	now = now.Add(sessionIdle)
	if get() != 401 {
		t.Fatal("idle session lives")
	}
}

func TestLoginTokens(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.s.auth.now = func() time.Time { return now }
	query := func() string { u, _ := url.Parse(e.s.LoginURL()); return "/?" + u.RawQuery }

	q := query()
	if q == query() {
		t.Fatal("tokens repeat")
	}
	if w := e.serve(e.request("GET", q, "")); w.Code != 303 {
		t.Fatal(w.Code)
	}
	w := e.serve(e.request("GET", q, ""))
	if w.Code != 401 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("reuse: %d", w.Code)
	}
	old := query()
	now = now.Add(loginTTL)
	if w := e.serve(e.request("GET", old, "")); w.Code != 401 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("expired: %d", w.Code)
	}

	// A foreign page can neither use a token nor cause a lockout.
	q = query()
	for range 3 * maxFailures {
		r := e.request("GET", "/?token=junk", "")
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		e.serve(r)
	}
	if w := e.serve(e.request("GET", q, "")); w.Code != 303 {
		t.Fatalf("after foreign junk: %d", w.Code)
	}

	now = now.Add(failureWindow)
	for range maxFailures {
		e.serve(e.request("GET", "/?token=junk", ""))
	}
	q = query()
	if w := e.serve(e.request("GET", "/?token=junk", "")); w.Code != 429 {
		t.Fatalf("not limited: %d", w.Code)
	}
	if w := e.serve(e.request("GET", q, "")); w.Code != 303 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("a right token was limited: %d", w.Code)
	}
	if w := e.do("GET", "/api/status", ""); w.Code != 200 {
		t.Fatal("browser failures locked out the CLI")
	}
	now = now.Add(failureWindow)
	if w := e.serve(e.request("GET", query(), "")); w.Code != 303 {
		t.Fatalf("still limited: %d", w.Code)
	}

	for range maxFailures {
		r := e.request("GET", "/api/status", "")
		r.Header.Set("Authorization", "Bearer wrong")
		expect(t, e.serve(r), 401, "unauthorized")
	}
	r := e.request("GET", "/api/status", "")
	r.Header.Set("Authorization", "Bearer wrong")
	expect(t, e.serve(r), 429, "unauthorized")
	expect(t, e.do("GET", "/api/status", ""), 200, "")
}

func TestHost(t *testing.T) {
	e := newEnv(t)
	port := strconv.Itoa(e.s.port)
	for _, host := range []string{"evil.example", "evil.example:" + port, "127.0.0.1", "127.0.0.1:1", "localhost." + ":" + port, "127.0.0.1.nip.io:" + port, ""} {
		u, _ := url.Parse(e.s.LoginURL())
		for _, p := range []string{"/api/status", "/", "/js/app.js", "/?" + u.RawQuery} {
			r := e.request("GET", p, "")
			r.Host = host
			r.Header.Set("Authorization", "Bearer "+e.token)
			w := e.serve(r)
			if w.Code != 403 || strings.Contains(w.Body.String(), "hello") || len(w.Result().Cookies()) != 0 {
				t.Errorf("Host %q %s: %d", host, p, w.Code)
			}
		}
	}
	r := e.request("GET", "/", "")
	r.Host = "localhost:" + port
	if w := e.serve(r); w.Code != 200 {
		t.Error(w.Code)
	}
}

func TestCSRF(t *testing.T) {
	e := newEnv(t)
	b := e.login()
	for name, change := range map[string]func(*http.Request){
		"no custom header":       func(r *http.Request) { r.Header.Del("X-Stowaway") },
		"form content type":      func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") },
		"text content type":      func(r *http.Request) { r.Header.Set("Content-Type", "text/plain;application/json") },
		"no content type":        func(r *http.Request) { r.Header.Del("Content-Type") },
		"foreign origin":         func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") },
		"foreign origin, bare":   func(r *http.Request) { r.Header.Set("Origin", "http://evil.example"); r.Header.Del("X-Stowaway") },
		"other port":             func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:1") },
		"null origin":            func(r *http.Request) { r.Header.Set("Origin", "null") },
		"same-site fetch":        func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		"preflight":              func(r *http.Request) { r.Method = "OPTIONS"; r.Header.Del("X-Stowaway") },
		"preflight with headers": func(r *http.Request) { r.Method = "OPTIONS"; r.Header.Set("Origin", "http://evil.example") },
	} {
		r := b.sign(e.request("POST", "/api/backup", "{}"))
		change(r)
		w := e.serve(r)
		if w.Code != 403 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		for h := range w.Header() {
			if strings.HasPrefix(h, "Access-Control-") {
				t.Errorf("%s: CORS header %s", name, h)
			}
		}
	}
	if e.f.called("start backup") {
		t.Fatal("a forged request worked")
	}
	r := b.sign(e.request("POST", "/api/backup", "{}"))
	r.Header.Set("Origin", "http://"+e.host())
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	if w := e.serve(r); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	for _, w := range []*httptest.ResponseRecorder{
		e.serve(e.request("GET", "/", "")),
		e.serve(e.request("GET", "/api/status", "")),
		e.do("GET", "/api/snapshots/latest/file?path=/C/other.txt", ""),
	} {
		h := w.Header()
		if !strings.HasPrefix(h.Get("Content-Security-Policy"), "default-src 'self'") || h.Get("X-Frame-Options") != "DENY" ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" ||
			h.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("headers: %v", h)
		}
	}
}

func TestStatic(t *testing.T) {
	e := newEnv(t)
	w := e.serve(e.request("GET", "/", ""))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
		t.Fatal(w.Code, w.Body)
	}
	if ct := e.serve(e.request("GET", "/js/app.js", "")).Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Error(ct)
	}
	for _, p := range []string{"/js", "/js/", "/.", "/..", "/../api-token", "/js/../index.html", "/%2e%2e/api-token",
		"/..%2fapi-token", "/js%5c..%5cindex.html", "/C:/Windows/win.ini", "//etc/passwd", "/index.html%00", "/missing"} {
		if w := e.serve(e.request("GET", p, "")); w.Code != 404 || strings.Contains(w.Body.String(), "app.js") {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	if w := e.serve(e.request("POST", "/", "")); w.Code != 405 {
		t.Error(w.Code)
	}
}

func TestBodyLimit(t *testing.T) {
	e := newEnv(t)
	big := `{"sources":["` + strings.Repeat("a", maxBody) + `"]}`
	expect(t, e.do("POST", "/api/scan", big), 413, "bad_request")
	r := e.request("POST", "/api/scan", big)
	r.ContentLength = -1 // chunked: only reading can tell
	r.Header.Set("Authorization", "Bearer "+e.token)
	expect(t, e.serve(r), 413, "bad_request")
	if e.f.called("Scan") {
		t.Fatal("scanned")
	}
}

func TestRange(t *testing.T) {
	e := newEnv(t)
	r := e.request("GET", "/api/snapshots/latest/file?path=/C/docs/a.txt", "")
	r.Header.Set("Authorization", "Bearer "+e.token)
	r.Header.Set("Range", "bytes=2-4")
	w := e.serve(r)
	if w.Code != 206 || w.Body.String() != "234" || w.Header().Get("Content-Range") != "bytes 2-4/10" ||
		!strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal(w.Code, w.Header(), w.Body)
	}
}

func TestContentDisposition(t *testing.T) {
	for _, name := range []string{
		"a\r\nSet-Cookie: x=1", `q".exe"; filename="evil`, "naïve ☃.txt", `..\..\x`, "a/b", "%0d%0a", "\x00", "..",
		"gpj\u202egnp.exe", strings.Repeat("é", 500), "bad\xffutf8",
	} {
		v := attachment(name)
		for _, c := range []byte(v) {
			if c < 0x20 || c > 0x7e {
				t.Fatalf("%q: byte %x in %q", name, c, v)
			}
		}
		kind, params, err := mime.ParseMediaType(v)
		got := params["filename"] // the decoded filename* wins
		if err != nil || kind != "attachment" || got == "" || got == ".." || strings.ContainsAny(got, "\r\n/\\\x00\u202e") {
			t.Errorf("%q: %q %v %q", name, got, err, v)
		}
	}
	if _, p, _ := mime.ParseMediaType(attachment("naïve ☃.txt")); p["filename"] != "naïve ☃.txt" {
		t.Error(p)
	}
}

func readZip(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(w.Code, err, w.Body)
	}
	out := map[string]string{}
	for _, f := range z.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

func TestZip(t *testing.T) {
	e := newEnv(t)
	got := readZip(t, e.do("GET", "/api/snapshots/latest/zip?path=/C/docs&path=/C/other.txt", ""))
	want := map[string]string{"docs/": "", "docs/a.txt": "0123456789", "docs/sub/": "", "docs/sub/b.txt": "bee", "other.txt": "other"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatal(got)
	}
	got = readZip(t, e.do("GET", "/api/snapshots/latest/zip?path=/", ""))
	if got["C/docs/sub/b.txt"] != "bee" {
		t.Fatal(got)
	}
}

func TestZipSlip(t *testing.T) {
	e := newEnv(t)
	names := []string{`..\..\evil`, "C:evil", `C:\Windows\x`, `\\host\share`, "a\x00b", ".. ", "...", "dup", "DUP"}
	for _, n := range names {
		e.f.rp.files["/"+n] = "x"
		e.f.rp.listing = append(e.f.rp.listing, repo.Entry{Name: n, Type: repo.TypeFile})
	}
	// Names that cannot be a child are dropped, and cannot loop.
	for _, n := range []string{"..", ".", "../../up", "/abs"} {
		e.f.rp.listing = append(e.f.rp.listing, repo.Entry{Name: n, Type: repo.TypeDir, Path: "/"})
	}
	got := readZip(t, e.do("GET", "/api/snapshots/latest/zip?path=/", ""))
	var all []string
	for n := range got {
		all = append(all, n)
		clean := strings.TrimSuffix(n, "/")
		for _, part := range strings.Split(clean, "/") {
			if strings.Trim(part, ". ") == "" || strings.ContainsAny(part, "\\:\x00") {
				t.Errorf("unsafe zip name %q", n)
			}
		}
	}
	slices.Sort(all)
	if len(all) != len(names) || got["DUP (2)"] != "x" {
		t.Fatalf("%q", all)
	}
}

func TestZipFailureBreaksConnection(t *testing.T) {
	e := newEnv(t)
	e.f.rp.openErr = io.ErrUnexpectedEOF
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Fatal("a failed zip ended normally")
		}
	}()
	e.do("GET", "/api/snapshots/latest/zip?path=/C/docs", "")
}

func TestListDir(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "z"), 0o700)
	os.WriteFile(filepath.Join(dir, "a"), []byte("SECRET"), 0o600)
	w := e.do("GET", "/api/fs?path="+url.QueryEscape(dir), "")
	var got dirListing
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 2 || got.Entries[0].Name != "z" || !got.Entries[0].Dir || got.Entries[1].Size != 6 ||
		got.Parent != filepath.Dir(dir) || strings.Contains(w.Body.String(), "SECRET") {
		t.Fatalf("%s", w.Body)
	}
	expect(t, e.do("GET", "/api/fs?path="+url.QueryEscape(filepath.Join(dir, "no")), ""), 404, "not_found")
	expect(t, e.do("GET", "/api/fs?path="+url.QueryEscape(filepath.Join(dir, "a")), ""), 400, "bad_request")
	expect(t, e.do("GET", "/api/fs?path="+url.QueryEscape(`\\.\pipe\`), ""), 400, "bad_request")
}

func TestListenAddress(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.168.1.2:80", "example.com:80", "127.0.0.1", "127.0.0.1:x"} {
		if s, err := New(newFake(), Options{Addr: addr, Home: t.TempDir()}); err == nil {
			s.Close()
			t.Errorf("%q accepted", addr)
		}
	}
	s, err := New(newFake(), Options{Addr: "localhost:0", Home: t.TempDir()})
	if err != nil || !strings.HasPrefix(s.URL(), "http://127.0.0.1:") {
		t.Fatal(err)
	}
	s.Close()
}

func TestDefaultPortFallback(t *testing.T) {
	if l, err := net.Listen("tcp", DefaultAddr); err == nil {
		defer l.Close()
	}
	s, err := New(newFake(), Options{Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.URL() == "http://"+DefaultAddr || s.port == 0 {
		t.Fatal(s.URL())
	}
}

// start serves over a real connection.
func start(t *testing.T, e *env) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.s.ListenAndServe(ctx) }()
	return func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("did not stop")
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

func TestEvents(t *testing.T) {
	before := runtime.NumGoroutine()
	e := newEnv(t)
	e.s.heartbeat = 50 * time.Millisecond
	e.s.writeTimeout = 100 * time.Millisecond // the stream must outlive it
	stop := start(t, e)
	client := &http.Client{Transport: &http.Transport{}}

	open := func() (*bufio.Scanner, io.Closer) {
		req, _ := http.NewRequest("GET", e.s.URL()+"/api/events", nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatal(res.Status)
		}
		return bufio.NewScanner(res.Body), res.Body
	}
	find := func(sc *bufio.Scanner, want string) {
		t.Helper()
		for sc.Scan() {
			if strings.Contains(sc.Text(), want) {
				return
			}
		}
		t.Fatalf("stream ended without %q: %v", want, sc.Err())
	}

	sc, body := open()
	find(sc, "event: status")
	find(sc, `"version":"test"`)
	for range 5 {
		find(sc, ": heartbeat")
	}
	e.f.events <- app.Event{Type: "log", Data: "one\ntwo"}
	find(sc, "event: log")
	find(sc, `data: "one\ntwo"`)
	body.Close()
	eventually(t, "still subscribed after disconnect", func() bool { return e.f.subs() == 0 })

	// A stream that is open when the server stops ends too.
	sc, body = open()
	find(sc, "event: status")
	stop()
	for sc.Scan() {
	}
	body.Close()
	client.CloseIdleConnections()
	eventually(t, "still subscribed after shutdown", func() bool { return e.f.subs() == 0 })
	eventually(t, "goroutines leaked", func() bool { return runtime.NumGoroutine() <= before+1 })
}

func TestServerInfo(t *testing.T) {
	e := newEnv(t)
	path := filepath.Join(e.s.home, "server.json")
	stop := start(t, e)
	var info Info
	eventually(t, "no server.json", func() bool { // a virus scanner may hold a new file for a moment
		b, err := os.ReadFile(path)
		return err == nil && json.Unmarshal(b, &info) == nil
	})
	if info.Port != e.s.port || info.PID != os.Getpid() {
		t.Fatalf("%+v", info)
	}
	res, err := http.Get(e.s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	stop()
	if _, err := os.Stat(path); err == nil {
		t.Fatal("server.json left behind")
	}
	// The API token survives a restart.
	s, err := New(e.f, Options{Addr: "127.0.0.1:0", Home: e.s.home})
	if err != nil || s.auth.api != hashOf(e.token) || len(e.token) != 64 {
		t.Fatal(err)
	}
	s.Close()
}

func TestKeyInUseStays(t *testing.T) {
	e := newEnv(t)
	e.f.keys = []repo.KeyInfo{{ID: "k1"}, {ID: "k2", Current: true}}
	expect(t, e.do("DELETE", "/api/keys/k2", ""), 400, "bad_request")
	if slices.Contains(e.f.calls, "RemoveKey") {
		t.Error("the key of this computer was removed")
	}
	expect(t, e.do("DELETE", "/api/keys/k1", ""), 200, "")
	if !slices.Contains(e.f.calls, "RemoveKey") {
		t.Error("the other key was not removed")
	}
}

func TestSuggestListsDefaultExcludes(t *testing.T) {
	e := newEnv(t)
	w := e.do("GET", "/api/suggest", "")
	var out struct {
		DefaultExcludes []string `json:"default_excludes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || !slices.Equal(out.DefaultExcludes, repo.DefaultExcludes()) {
		t.Errorf("%v %s", err, w.Body)
	}
}

func TestSessionNeedsBothHalves(t *testing.T) {
	e := newEnv(t)
	a, b := e.login(), e.login()
	const target = "/api/status"
	r := e.request("GET", target, "")
	r.AddCookie(a.cookie)
	expect(t, e.serve(r), 401, "unauthorized")
	r = e.request("GET", target, "")
	r.Header.Set("X-Stowaway-Key", a.key)
	expect(t, e.serve(r), 401, "unauthorized")
	expect(t, e.serve(browser{a.cookie, b.key}.sign(e.request("GET", target, ""))), 401, "unauthorized")
	expect(t, e.serve(browser{a.cookie, a.cookie.Value}.sign(e.request("GET", target, ""))), 401, "unauthorized")
	if e.f.called("Status") {
		t.Fatal("reached the service")
	}
	expect(t, e.serve(a.sign(e.request("GET", target, ""))), 200, "")

	// A used link in a signed-in browser shows the page, without a new key.
	u, _ := url.Parse(e.s.LoginURL())
	e.serve(e.request("GET", "/?"+u.RawQuery, ""))
	r = e.request("GET", "/?"+u.RawQuery, "")
	r.AddCookie(a.cookie)
	w := e.serve(r)
	if w.Code != 303 || w.Header().Get("Location") != "/" || len(w.Result().Cookies()) != 0 {
		t.Fatal(w.Code, w.Header())
	}
}

func TestDownloadTickets(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.s.auth.now = func() time.Time { return now }
	e.f.rp.files["/C/it's é.txt"] = "quoted"
	a, other := e.login(), e.login()

	link := func(path string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"path": path})
		return e.serve(a.sign(e.request("POST", "/api/downloads", string(body))))
	}
	ticketed := func(path string) string {
		t.Helper()
		w := link(path)
		var out struct{ URL string }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || !strings.HasPrefix(out.URL, path+"&ticket=") {
			t.Fatal(w.Code, w.Body)
		}
		return out.URL
	}
	get := func(target string, c *http.Cookie) *httptest.ResponseRecorder {
		r := e.request("GET", target, "")
		if c != nil {
			r.AddCookie(c)
		}
		return e.serve(r)
	}

	const file = "/api/snapshots/latest/file?path=%2FC%2Fdocs%2Fa.txt"
	u := ticketed(file)
	for range 3 { // reusable
		if w := get(u, a.cookie); w.Code != 200 || w.Body.String() != "0123456789" {
			t.Fatal(w.Code, w.Body)
		}
	}
	// A browser may escape the query in its own way.
	quoted := ticketed("/api/snapshots/latest/file?path=%2FC%2Fit's%20%C3%A9.txt")
	if w := get(strings.NewReplacer("'", "%27", "%20", "+").Replace(quoted), a.cookie); w.Body.String() != "quoted" {
		t.Fatal(w.Code, w.Body)
	}
	if w := get(ticketed("/api/snapshots/latest/zip?path=%2FC%2Fdocs"), a.cookie); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}

	_, ticket, _ := strings.Cut(u, "&ticket=")
	expect(t, get(u, nil), 401, "unauthorized")
	expect(t, get(u, other.cookie), 401, "unauthorized")
	for _, bad := range []string{
		"/api/snapshots/latest/file?path=%2FC%2Fother.txt&ticket=" + ticket,
		"/api/snapshots/latest/zip?path=%2FC%2Fdocs%2Fa.txt&ticket=" + ticket,
		"/api/snapshots/abc/file?path=%2FC%2Fdocs%2Fa.txt&ticket=" + ticket,
		u + "&path=%2FC%2Fother.txt",
		u + "&ticket=x",
		file + "&ticket=",
		"/api/status?ticket=" + ticket,
	} {
		expect(t, get(bad, a.cookie), 401, "unauthorized")
	}
	r := e.request("GET", u, "")
	r.AddCookie(a.cookie)
	r.Header.Set("Sec-Fetch-Site", "same-site")
	expect(t, e.serve(r), 403, "unauthorized")
	r = e.request("HEAD", u, "")
	r.AddCookie(a.cookie)
	if w := e.serve(r); w.Code != 401 {
		t.Error("HEAD:", w.Code)
	}

	for _, p := range []string{"/api/status?x=1", "/api/snapshots/latest/file", "/api/snapshots/latest/ls?path=/", "/api/snapshots//file?path=a",
		"/api/snapshots/../file?path=a", "//evil/api/snapshots/latest/file?path=a", "http://evil/api/snapshots/latest/file?path=a",
		file + "&ticket=x", file + "#x", ""} {
		expect(t, link(p), 400, "bad_request")
	}
	expect(t, e.do("POST", "/api/downloads", `{"path":"`+file+`"}`), 403, "unauthorized")

	now = now.Add(ticketTTL)
	expect(t, get(u, a.cookie), 401, "unauthorized")

	for range maxTickets + 5 {
		e.s.auth.newTicket(digest{}, "x")
	}
	if len(e.s.auth.tickets) != maxTickets {
		t.Error(len(e.s.auth.tickets))
	}
}

func TestLinuxBrowserLinksExpireSooner(t *testing.T) {
	if linkTTL("linux", true) != 30*time.Second || linkTTL("linux", false) != loginTTL || linkTTL("windows", true) != loginTTL {
		t.Fatal("wrong lifetime")
	}
	e := newEnv(t)
	now := time.Now()
	e.s.auth.now = func() time.Time { return now }
	u, _ := url.Parse(e.s.loginURL(shortLoginTTL))
	now = now.Add(shortLoginTTL)
	if w := e.serve(e.request("GET", "/?"+u.RawQuery, "")); w.Code != 401 {
		t.Fatal(w.Code)
	}
}
