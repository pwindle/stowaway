package s3store

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

// stored counts the versions and delete markers kept for key.
func (f *fake) stored(key string) (n int) {
	f.set(func() { n = len(f.history["vault/"+key]) })
	return n
}

func (f *fake) rewrite(t *testing.T, b storage.Backend, key string) {
	t.Helper()
	// A neighbour whose name starts with the key must be left alone.
	for _, k := range []string{key + "-x", key, key, key, key, key} {
		if err := b.Put(context.Background(), k, []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeleteRemovesVersions(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name       string
		option     string
		versioning string
		tune       func(f *fake)
		left       int // versions and markers of the key after Delete
	}{
		{name: "versioned", versioning: "Enabled", left: 0},
		{name: "suspended", versioning: "Suspended", left: 0},
		{name: "forced", option: "true", versioning: "Enabled", tune: func(f *fake) { f.noVersioning = &s3Err{403, "AccessDenied", "no"} }, left: 0},
		{name: "off", option: "false", versioning: "Enabled", left: 6},
		{name: "may not ask", versioning: "Enabled", tune: func(f *fake) { f.noVersioning = &s3Err{403, "AccessDenied", "no"} }, left: 6},
		{name: "not implemented", versioning: "Enabled", tune: func(f *fake) { f.noVersioning = &s3Err{501, "NotImplemented", "no"} }, left: 6},
		{name: "may not list versions", versioning: "Enabled", tune: func(f *fake) { f.noVersions = &s3Err{403, "AccessDenied", "no"} }, left: 6},
		{name: "may not purge", versioning: "Enabled", tune: func(f *fake) { f.noPurge = &s3Err{403, "AccessDenied", "object is locked"} }, left: 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t)
			f.versioning = c.versioning
			extra := map[string]string{}
			if c.option != "" {
				extra["delete_versions"] = c.option
			}
			b := f.open(t, extra)
			f.rewrite(t, b, "data/a")
			if c.tune != nil {
				f.set(func() { c.tune(f) })
			}
			if err := b.Delete(ctx, "data/a"); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Stat(ctx, "data/a"); !errors.Is(err, storage.ErrNotExist) {
				t.Fatalf("Stat after Delete: %v", err)
			}
			if got := f.stored("data/a"); got != c.left {
				t.Errorf("%d versions left, want %d", got, c.left)
			}
			if got := f.stored("data/a-x"); got != 1 {
				t.Errorf("neighbour has %d versions", got)
			}
			if err := b.Delete(ctx, "data/a"); err != nil {
				t.Errorf("Delete again: %v", err)
			}
			if got := f.stored("data/a"); c.left == 0 && got != 0 {
				t.Errorf("deleting a missing key left %d versions, want %d", got, c.left)
			}
		})
	}
}

func TestDeleteVersionsFailures(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.versioning = "Enabled"
	b := f.open(t, nil)
	f.rewrite(t, b, "data/a")

	// A passing failure must not be taken for "not versioned".
	f.set(func() { f.noVersioning = &s3Err{500, "InternalError", "try later"} })
	wantRetryable(t, b.Delete(ctx, "data/a"))
	f.set(func() { f.noVersioning, f.noVersions = nil, &s3Err{503, "SlowDown", "busy"} })
	wantRetryable(t, b.Delete(ctx, "data/a"))
	if f.stored("data/a") != 5 {
		t.Fatalf("%d versions after failures", f.stored("data/a"))
	}

	forced := f.open(t, map[string]string{"delete_versions": "true"})
	f.set(func() { f.noVersions = &s3Err{403, "AccessDenied", "no"} })
	wantPermanent(t, forced.Delete(ctx, "data/a"))

	_, err := open(ctx, f.config(map[string]string{"delete_versions": "maybe"}), nil)
	wantPermanent(t, err)
}

func TestVersionedConformance(t *testing.T) {
	f := newFake(t)
	f.versioning = "Enabled"
	storagetest.Run(t, f.open(t, nil))
	f.set(func() {
		for key, vs := range f.history {
			if len(vs) != 0 {
				t.Errorf("%s: %d versions left behind", key, len(vs))
			}
		}
	})
}

// A 404 without an S3 error document comes from something else: a proxy, a
// gateway in maintenance, a wrong address. It says nothing about the object.
func TestForeign404IsNotNotExist(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	b := f.open(t, nil)
	if err := b.Put(ctx, "data/a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	f.set(func() {
		f.raw = func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(404)
			io.WriteString(w, "404 page not found\n")
			return true
		}
	})
	_, getErr := b.Get(ctx, "data/a", 0, -1)
	_, statErr := b.Stat(ctx, "data/a")
	for _, err := range []error{getErr, statErr, b.Delete(ctx, "data/a"), b.Put(ctx, "data/a", []byte("x"))} {
		wantRetryable(t, err)
	}
}

func TestForeign200IsNotAnEmptyListing(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	b := f.open(t, nil)
	if err := b.Put(ctx, "data/a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	f.set(func() {
		f.raw = func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html><body>Down for maintenance</body></html>")
			return true
		}
	})
	n := 0
	if err := b.List(ctx, "", func(storage.Info) error { n++; return nil }); err == nil {
		t.Fatalf("listed %d objects from a maintenance page", n)
	}
	if err := b.Delete(ctx, "data/a"); err == nil {
		t.Fatal("Delete succeeded on a maintenance page")
	}
}

// Headers arrive, the body never does.
func TestStalledAnswerEnds(t *testing.T) {
	old := netStall
	netStall = 300 * time.Millisecond
	defer func() { netStall = old }()
	f := newFake(t)
	b := f.open(t, nil)
	f.set(func() {
		f.raw = func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Length", "1000")
			io.WriteString(w, "<"+strings.Repeat(" ", 10))
			w.(http.Flusher).Flush()
			f.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-f.quit:
			}
			f.mu.Lock()
			return true
		}
	})
	done := make(chan error, 3)
	go func() { done <- b.List(context.Background(), "", func(storage.Info) error { return nil }) }()
	go func() { _, err := b.Stat(context.Background(), "data/a"); done <- err }()
	go func() { done <- b.Delete(context.Background(), "data/a") }()
	for range 3 {
		select {
		case err := <-done:
			if err == nil || errors.Is(err, storage.ErrNotExist) {
				t.Errorf("got %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("hung on a stalled answer")
		}
	}
}

func TestBackblazeIsAlwaysVersioned(t *testing.T) {
	for host, want := range map[string]bool{
		"s3.us-west-004.backblazeb2.com": true, "S3.EU-CENTRAL-003.BACKBLAZEB2.COM:443": true,
		"backblazeb2.com.example.org": false, "s3.wasabisys.com": false,
	} {
		if isB2(host) != want {
			t.Errorf("%s: %v", host, !want)
		}
	}
}
