package webdavstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/webdav"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

const password = "app-password-test"

type server struct {
	*httptest.Server
	fs webdav.FileSystem

	ignoreRange atomic.Bool
	noMove      atomic.Bool
	cut         atomic.Int64 // cut the next PUT or GET after this many bytes
	status      atomic.Int64 // answer PUT with this status
}

type cutReader struct {
	io.ReadCloser
	left int64
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("connection cut")
	}
	n, err := c.ReadCloser.Read(p[:min(int64(len(p)), c.left)])
	c.left -= int64(n)
	return n, err
}

type cutWriter struct {
	http.ResponseWriter
	left int64
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		c.ResponseWriter.Write(p[:c.left])
		c.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	c.left -= int64(len(p))
	return c.ResponseWriter.Write(p)
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{fs: webdav.NewMemFS()}
	dav := &webdav.Handler{Prefix: "/dav", FileSystem: s.fs, LockSystem: webdav.NewMemLS()}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "u" || p != password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "MOVE" && s.noMove.Load():
			w.WriteHeader(http.StatusNotImplemented)
			return
		case r.Method == http.MethodPut && s.status.Load() != 0:
			w.WriteHeader(int(s.status.Load()))
			return
		}
		if s.ignoreRange.Load() {
			r.Header.Del("Range")
		}
		if r.Method == http.MethodPut || r.Method == http.MethodGet {
			if n := s.cut.Swap(0); n > 0 {
				if r.Method == http.MethodGet {
					w = &cutWriter{w, n}
				} else {
					// Let the server store what arrived, then drop the line.
					r.Body = &cutReader{r.Body, n}
					dav.ServeHTTP(httptest.NewRecorder(), r)
					panic(http.ErrAbortHandler)
				}
			}
		}
		dav.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) open(t *testing.T) storage.Backend {
	t.Helper()
	b, err := storage.Open(context.Background(), s.config(s.URL+"/dav/repo"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func (s *server) config(u string) storage.Config {
	return storage.Config{Type: "webdav",
		Params:  map[string]string{"url": u, "user": "u"},
		Secrets: map[string]string{"password": password}}
}

func count(t *testing.T, b storage.Backend) int {
	t.Helper()
	n := 0
	if err := b.List(context.Background(), "", func(storage.Info) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestConformance(t *testing.T) {
	storagetest.Run(t, newServer(t).open(t))
}

func TestConformanceIgnoringRange(t *testing.T) {
	s := newServer(t)
	s.ignoreRange.Store(true)
	storagetest.Run(t, s.open(t))
}

func TestConformanceWithoutMove(t *testing.T) {
	s := newServer(t)
	s.noMove.Store(true)
	storagetest.Run(t, s.open(t))
}

func TestInterrupted(t *testing.T) {
	ctx := context.Background()
	for _, noMove := range []bool{false, true} {
		s := newServer(t)
		s.noMove.Store(noMove)
		b := s.open(t)
		data := make([]byte, 4<<20)
		rand.Read(data)
		if err := b.Put(ctx, "data/aa/warm", []byte("x")); err != nil {
			t.Fatal(err)
		}

		s.cut.Store(1 << 20)
		err := b.Put(ctx, "data/aa/big", data)
		if err == nil || errors.Is(err, storage.ErrPermanent) || errors.Is(err, storage.ErrNotExist) {
			t.Fatalf("noMove=%v: interrupted put: %v", noMove, err)
		}
		if n := count(t, b); n != 1 {
			t.Fatalf("noMove=%v: %d objects after interrupted put", noMove, n)
		}

		r := storage.WithRetry(b, storage.RetryOptions{Base: time.Millisecond})
		s.cut.Store(1 << 20)
		if err := r.Put(ctx, "data/aa/big", data); err != nil {
			t.Fatal(err)
		}
		s.cut.Store(1 << 20)
		got, err := r.Get(ctx, "data/aa/big", 0, -1)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("get after cut: %d bytes, %v", len(got), err)
		}
		s.cut.Store(100)
		if got, err := b.Get(ctx, "data/aa/big", 10, 1000); err == nil {
			t.Fatalf("short ranged read returned %d bytes as success", len(got))
		}
	}
}

func TestLeftoverTemp(t *testing.T) {
	s := newServer(t)
	b := s.open(t)
	f, err := s.fs.OpenFile(context.Background(), "/repo/"+tmpPrefix+"x", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("partial"))
	f.Close()
	if n := count(t, b); n != 0 {
		t.Fatalf("temp file listed (%d)", n)
	}
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)

	cfg := s.config(s.URL + "/dav/repo")
	cfg.Secrets["password"] = "wrong-secret-value"
	_, err := storage.Open(ctx, cfg)
	if !errors.Is(err, storage.ErrPermanent) || strings.Contains(err.Error(), "wrong-secret-value") {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := storage.Open(ctx, s.config(s.URL+"/dav/no/such/repo")); !errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("missing parent: %v", err)
	}

	b := s.open(t)
	for code, permanent := range map[int]bool{401: true, 403: true, 507: true, 429: false, 500: false, 503: false} {
		s.status.Store(int64(code))
		err := b.Put(ctx, "data/x", []byte("x"))
		if err == nil || errors.Is(err, storage.ErrPermanent) != permanent {
			t.Errorf("%d: %v", code, err)
		}
	}
}

// A cached folder that disappears is created again.
func TestFolderRemoved(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	b := s.open(t)
	if err := b.Put(ctx, "data/aa/x", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.fs.RemoveAll(ctx, "/repo/data"); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "data/aa/x", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, "data"); err != nil || count(t, b) != 1 {
		t.Fatalf("Delete of a folder name must do nothing: %v", err)
	}
}

func TestPlainHTTP(t *testing.T) {
	cfg := storage.Config{Type: "webdav", Params: map[string]string{"url": "http://user:topsecret@192.0.2.1/dav"}}
	_, err := storage.Open(context.Background(), cfg)
	if !errors.Is(err, storage.ErrPermanent) || !strings.Contains(err.Error(), "allow_http") || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("got %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cfg.Params["url"] += "?allow_http=true"
	_, err = storage.Open(ctx, cfg)
	if err == nil || errors.Is(err, storage.ErrPermanent) || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("got %v", err)
	}
}

func TestRedirects(t *testing.T) {
	s := newServer(t)
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	away := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer away.Close()
	if _, err := storage.Open(context.Background(), s.config(away.URL+"/dav")); !errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("cross-host redirect: %v", err)
	}
	if leaked.Load() {
		t.Fatal("credentials sent to another host")
	}
}

func TestParseListing(t *testing.T) {
	base, _ := url.Parse("https://host/dav/repo/data/")
	for name, hrefs := range map[string][3]string{
		"absolute": {"https://host/dav/repo/data/", "https://host/dav/repo/data/%7Ea", "https://host/dav/repo/data/sub/"},
		"rooted":   {"/dav/repo/data", "/dav/repo/data/%7ea", "/dav/repo/data/sub"},
		"relative": {"./", "~a", "sub/"},
		"proxied":  {"/internal/x/", "/internal/x/~a", "/internal/x/sub/"},
	} {
		xml := `<?xml version="1.0"?><x:multistatus xmlns:x="DAV:">`
		for i, h := range hrefs {
			prop := `<x:resourcetype><x:collection/></x:resourcetype>`
			if i == 1 {
				prop = `<x:resourcetype/><x:getcontentlength>7</x:getcontentlength>`
			}
			xml += `<x:response><x:href>` + h + `</x:href><x:propstat><x:prop>` + prop +
				`</x:prop><x:status>HTTP/1.1 200 OK</x:status></x:propstat>` +
				`<x:propstat><x:prop><x:quota/></x:prop><x:status>HTTP/1.1 404 Not Found</x:status></x:propstat></x:response>`
		}
		entries, err := parseMultistatus(strings.NewReader(xml+`</x:multistatus>`), base)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		kids, err := children(entries, base.Path)
		if err != nil || len(kids) != 2 || kids[0].size != 7 || !strings.HasSuffix(kids[0].path, "/~a") || !kids[1].dir {
			t.Fatalf("%s: %+v, %v", name, kids, err)
		}
		if _, err := parseMultistatus(strings.NewReader(xml), base); err == nil {
			t.Fatalf("%s: truncated listing accepted", name)
		}
	}
}

// Somebody who looks for a backup and mistypes the folder must not create one.
func TestExpectExisting(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	c := s.config(s.URL + "/dav/mistyped")
	c.Params["expect_existing"] = "true"
	if _, err := storage.Open(ctx, c); err == nil {
		t.Fatal("opened a folder that does not exist")
	}
	if _, err := s.fs.Stat(ctx, "/mistyped"); err == nil {
		t.Fatal("the folder was created")
	}
	s.open(t)
	c.Params["url"] = s.URL + "/dav/repo"
	if _, err := storage.Open(ctx, c); err != nil {
		t.Fatal(err)
	}
}
