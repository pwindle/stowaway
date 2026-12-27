package webdavstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"stowaway/internal/storage"
)

func TestLostFolderIsNotNotExist(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	b, err := storage.Open(ctx, storage.Config{Type: "webdav",
		Params:  map[string]string{"url": s.URL + "/dav/repo", "user": "u"},
		Secrets: map[string]string{"password": password}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for _, k := range []string{"config", "data/00/a"} {
		if err := b.Put(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Stat(ctx, "config"); err != nil {
		t.Fatal(err)
	}
	outage := func(what string) {
		t.Helper()
		_, getErr := b.Get(ctx, "data/00/a", 0, -1)
		_, statErr := b.Stat(ctx, "data/00/a")
		_, confErr := b.Get(ctx, "config", 0, -1)
		for _, err := range []error{getErr, statErr, confErr} {
			if err == nil || errors.Is(err, storage.ErrNotExist) {
				t.Errorf("%s: %v", what, err)
			}
		}
		if err := b.List(ctx, "", func(storage.Info) error { return nil }); err == nil {
			t.Errorf("%s: List succeeded", what)
		}
	}
	if err := s.fs.Rename(ctx, "/repo", "/moved"); err != nil {
		t.Fatal(err)
	}
	outage("folder gone")
	if err := s.fs.Mkdir(ctx, "/repo", 0o700); err != nil {
		t.Fatal(err)
	}
	outage("folder empty")
}

// A failed property other than "not found" may hide that an entry is a folder,
// whose contents would then be left out.
func TestFailedPropertiesFailTheListing(t *testing.T) {
	reply := `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">` +
		`<d:response><d:href>/repo/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>` +
		`<d:response><d:href>/repo/data</d:href>` +
		`<d:propstat><d:prop><d:getcontentlength>4096</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>` +
		`<d:propstat><d:prop><d:resourcetype/></d:prop><d:status>HTTP/1.1 500 Internal Server Error</d:status></d:propstat></d:response>` +
		`</d:multistatus>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		io.WriteString(w, reply)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL + "/repo/")
	if es, err := parseMultistatus(strings.NewReader(reply), u); err == nil {
		t.Fatalf("accepted: %+v", es)
	}
}
