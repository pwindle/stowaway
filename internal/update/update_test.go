package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func key(t *testing.T, b byte) *SigningKey {
	t.Helper()
	k, err := NewSigningKey(bytes.Repeat([]byte{b}, SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSignatures(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	feed, err := k.Sign(Release{Version: "1.2.3", Notes: "Better."})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := Open(feed, k.Public()+"\n"); err != nil || r.Version != "1.2.3" {
		t.Fatal(r, err)
	}
	if _, err := Open(feed, other.Public()); err == nil {
		t.Error("accepted the feed of somebody else")
	}
	if _, err := Open(feed, ""); err == nil {
		t.Error("accepted a feed without a key")
	}
	// Each signature has to be right by itself.
	theirs, _ := other.Sign(Release{Version: "1.2.3", Notes: "Better."})
	for name, spoil := range map[string]func(e, o *envelope){
		"content": func(e, o *envelope) { e.Release = bytes.Replace(e.Release, []byte("1.2.3"), []byte("9.2.3"), 1) },
		"ed25519": func(e, o *envelope) { e.Ed25519 = o.Ed25519 },
		"mldsa65": func(e, o *envelope) { e.MLDSA65 = o.MLDSA65 },
		"no ed":   func(e, o *envelope) { e.Ed25519 = nil },
		"no ml":   func(e, o *envelope) { e.MLDSA65 = nil },
	} {
		var e, o envelope
		json.Unmarshal(feed, &e)
		json.Unmarshal(theirs, &o)
		spoil(&e, &o)
		b, _ := json.Marshal(e)
		if _, err := Open(b, k.Public()); err == nil {
			t.Errorf("accepted a feed with a wrong %s", name)
		}
	}
	if _, err := k.Sign(Release{Version: "latest"}); err == nil {
		t.Error("signed a release without a proper version")
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.2.0", "0.1.0", true}, {"0.10.0", "0.9.9", true}, {"1.0.0", "1.0.0", false}, {"0.9.9", "0.10.0", false},
		{"1.0", "0.1.0", false}, {"2.0.0-beta", "1.0.0", false}, {"", "", false}, {"99999999999999999999.0.0", "1.0.0", false}} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestDownload(t *testing.T) {
	body := []byte("the new program")
	sum := sha256.Sum256(body)
	good := File{Name: Program, URL: "files/new.exe", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
	k := key(t, 1)
	var feed []byte
	mux := http.NewServeMux()
	mux.HandleFunc("/feed.json", func(w http.ResponseWriter, r *http.Request) { w.Write(feed) })
	mux.HandleFunc("/files/new.exe", func(w http.ResponseWriter, r *http.Request) { w.Write(body) })
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://example.invalid/x", 302) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	src := Source{srv.URL + "/feed.json", k.Public()}
	try := func(f ...File) (string, []string, error) {
		feed, _ = k.Sign(Release{Version: "2.0.0", Files: map[string][]File{runtime.GOOS + "/" + runtime.GOARCH: f}})
		r, err := src.Latest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		names, err := src.Download(context.Background(), r, dir)
		return dir, names, err
	}
	dir, names, err := try(good)
	if b, _ := os.ReadFile(Staged(dir, Program)); err != nil || len(names) != 1 || !bytes.Equal(b, body) {
		t.Fatal(names, err)
	}
	bad := func(what string, change func(f *File)) {
		f := good
		change(&f)
		dir, _, err := try(f)
		if err == nil {
			t.Error("accepted a file with", what)
		}
		if left, _ := os.ReadDir(dir); len(left) > 0 {
			t.Error(what, "left", left)
		}
	}
	bad("another hash", func(f *File) { f.SHA256 = strings.Repeat("ab", 32) })
	bad("no hash", func(f *File) { f.SHA256 = "" })
	bad("a smaller size", func(f *File) { f.Size-- })
	bad("a larger size", func(f *File) { f.Size++ })
	bad("a path for a name", func(f *File) { f.Name = `..\` + Program })
	bad("a redirect to http", func(f *File) { f.URL = "/away" })
	bad("a plain http address", func(f *File) { f.URL = "http://example.invalid/new.exe" })
}

func TestSwap(t *testing.T) {
	dir := t.TempDir()
	put := func(name, s string) { os.WriteFile(filepath.Join(dir, name), []byte(s), 0o755) }
	is := func(name, want string) {
		t.Helper()
		if b, _ := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s is %q, not %q", name, b, want)
		}
	}
	both := []string{Launcher, Program}
	put(Program, "1")
	put(Launcher, "1")
	put(stagedName(Program), "2")
	put(stagedName(Launcher), "2")
	if err := Swap(dir, both); err != nil {
		t.Fatal(err)
	}
	is(Program, "2")
	is(oldName(Program), "1")
	if err := Undo(dir, both); err != nil {
		t.Fatal(err)
	}
	is(Program, "1")
	is(Launcher, "1")

	// One of two is missing: nothing changes.
	put(stagedName(Launcher), "2")
	if err := Swap(dir, both); err == nil {
		t.Error("swapped a file that is not there")
	}
	is(Program, "1")
	is(Launcher, "1")

	// The computer died between the two renames.
	os.Rename(filepath.Join(dir, Program), filepath.Join(dir, oldName(Program)))
	Recover(dir, Program)
	is(Program, "1")
	put(oldName(Program), "0")
	Recover(dir, Program)
	is(Program, "1")
	Tidy(dir)
	if left, _ := os.ReadDir(dir); len(left) != 2 {
		t.Error(left)
	}
	// A first installation has nothing to put aside.
	fresh := t.TempDir()
	os.WriteFile(Staged(fresh, Program), []byte("1"), 0o755)
	if err := Swap(fresh, []string{Program}); err != nil {
		t.Error(err)
	}
}
