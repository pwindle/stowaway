package repo

import (
	"bytes"
	"crypto/sha256"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"stowaway/internal/crypto"
)

// NewTestSum is a plain SHA-256, for comparing contents in tests.
func NewTestSum(b []byte) [32]byte { return sha256.Sum256(b) }

func TestChunker(t *testing.T) {
	p := chunkParams{defaultMinChunk, defaultAvgChunk, defaultMaxChunk}
	tab := newChunkTable(p, [32]byte{1})
	data := random(40<<20, 7)
	split := func(tab *chunkTable, r io.Reader) (cuts []int, all []byte) {
		c := tab.reader(r)
		for {
			b, err := c.next()
			if err == io.EOF {
				return
			} else if err != nil {
				t.Fatal(err)
			}
			cuts = append(cuts, len(b))
			all = append(all, b...)
		}
	}
	a, all := split(tab, bytes.NewReader(data))
	if !bytes.Equal(all, data) {
		t.Fatal("chunks do not add up to the input")
	}
	for i, n := range a {
		if n > p.Max || n < p.Min && i < len(a)-1 {
			t.Errorf("chunk %d has %d bytes", i, n)
		}
	}
	if avg := len(data) / len(a); avg < p.Avg/2 || avg > p.Avg*2 {
		t.Errorf("average chunk %d", avg)
	}
	b, _ := split(tab, iotest.HalfReader(bytes.NewReader(data)))
	if len(a) != len(b) {
		t.Error("cuts depend on how the input is read")
	}
	c, _ := split(newChunkTable(p, [32]byte{2}), bytes.NewReader(data))
	if len(c) == len(a) && c[0] == a[0] {
		t.Error("cuts do not depend on the secret")
	}
	if cuts, _ := split(tab, bytes.NewReader(nil)); len(cuts) != 0 {
		t.Error("an empty file has chunks")
	}
	if cuts, _ := split(tab, bytes.NewReader(make([]byte, 20<<20))); cuts[0] > p.Max {
		t.Error("zeros exceed the maximum")
	}
}

func TestPaths(t *testing.T) {
	for _, c := range []struct{ goos, native, snap string }{
		{"windows", `C:\Users\me`, "/C/Users/me"},
		{"windows", `d:\`, "/D"},
		{"windows", `C:/mixed\slashes`, "/C/mixed/slashes"},
		{"windows", `\\nas\files\a b`, "/UNC/nas/files/a b"},
		{"windows", `\\?\C:\long`, "/C/long"},
		{"windows", `\\?\UNC\nas\files`, "/UNC/nas/files"},
		{"linux", "/home/me/", "/home/me"},
		{"linux", "/", "/"},
	} {
		got, err := snapshotPath(c.goos, c.native)
		if err != nil || got != c.snap {
			t.Errorf("snapshotPath(%q) = %q, %v; want %q", c.native, got, err, c.snap)
		}
		back, err := nativePath(c.goos, got)
		if err != nil {
			t.Errorf("nativePath(%q): %v", got, err)
		}
		if again, _ := snapshotPath(c.goos, back); again != got {
			t.Errorf("%q does not survive the way back: %q", c.native, back)
		}
	}
	for _, bad := range []string{"relative", `C:relative`, `\rooted`, "", `\\server`} {
		if got, err := snapshotPath("windows", bad); err == nil {
			t.Errorf("snapshotPath accepted %q as %q", bad, got)
		}
	}
	for _, bad := range []string{"a:b", "NUL", "nul.txt", "com1", "COM¹.log", "trail.", "trail ", "a<b", "x\x01", "CONIN$", "aux .c"} {
		if windowsName(bad) == nil {
			t.Errorf("windowsName accepted %q", bad)
		}
	}
	for _, ok := range []string{"a.b", "company", "nullable.txt", ".hidden", "COM10", "文件", "a b"} {
		if err := windowsName(ok); err != nil {
			t.Error(err)
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00"} {
		if safeName(bad) {
			t.Errorf("safeName accepted %q", bad)
		}
	}
}

func TestDefaultExcludes(t *testing.T) {
	for goos, cases := range map[string]map[string]bool{
		"windows": {
			"/C/pagefile.sys": true, "/D/$RECYCLE.BIN": true, "/C/Users/x/AppData/Local/Temp": true,
			"/C/Users/x/AppData/Local/Google/Chrome/User Data/Default/Cache":     true,
			"/C/Users/x/AppData/Local/Google/Chrome/User Data/Default/Bookmarks": false,
			"/C/Users/x/Documents/Temp":                                          false, "/C/Users/x/pagefile.sys": false, "/C/Users/x/.git": false,
			"/C/Users/x/OneDrive": false, "/C/Users/x/project/node_modules": false, "/C/Users/x/AppData/Roaming": false,
		},
		"linux":  {"/proc": true, "/home/a/.cache": true, "/home/a/tmp": false, "/home/a/.config": false},
		"darwin": {"/Users/a/Library/Caches": true, "/Users/a/Library/Mail": false, "/Users/a/.Trash": true},
	} {
		e, err := newExcluderFor(goos, BackupOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for p, want := range cases {
			why, sift := e.enter(nil, nil, "/nonexistent", p, p[bytes.LastIndexByte([]byte(p), '/')+1:], true)
			if got := why != ""; got != want || sift != nil {
				t.Errorf("%s: %s excluded = %v, want %v", goos, p, got, want)
			}
		}
	}
}

func TestPackEncoding(t *testing.T) {
	k := crypto.NewMasterKey().Derive()
	b := &packBuilder{kind: crypto.Data}
	for i := range 5 {
		p := random(100*i+1, uint64(i))
		id := k.BlobID(crypto.Data, p)
		b.add(id, k.SealBlob(nil, crypto.Data, id, encodeBlob(p)), len(p))
	}
	info := b.finish(k, 1234)
	got, err := parsePack(k, b.buf)
	if err != nil || got.id != info.id || len(got.blobs) != 5 || got.blobs[4] != info.blobs[4] {
		t.Fatal(got, err)
	}
	for n := range len(b.buf) {
		if _, err := parsePack(k, b.buf[:n]); err == nil {
			t.Fatalf("accepted a pack cut to %d bytes", n)
		}
	}
	info.trashed = -99
	enc := encodePacks([]*packInfo{info, {id: crypto.ID{1}, kind: crypto.Tree, size: 7}})
	dec, err := decodePacks(enc)
	if err != nil || len(dec) != 2 || dec[0].trashed != -99 || dec[0].created != 1234 || dec[0].blobs[4] != info.blobs[4] {
		t.Fatal(dec, err)
	}
	for n := range len(enc) {
		if _, err := decodePacks(enc[:n]); err == nil {
			t.Fatalf("accepted a pack list cut to %d bytes", n)
		}
	}
}

func FuzzDecodePacks(f *testing.F) {
	f.Add(encodePacks([]*packInfo{{size: 100, blobs: []packBlob{{length: 50, raw: 10}}}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		if ps, err := decodePacks(b); err == nil && !bytes.Equal(encodePacks(ps), b) {
			t.Error("decoding is not the inverse of encoding")
		}
	})
}

func TestPolicy(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	var snaps []Snapshot
	for h := range 24 * 800 { // hourly for 800 days, newest first
		snaps = append(snaps, Snapshot{Time: now.Add(-time.Duration(h) * time.Hour), Host: "a", Sources: []string{"/x"}})
	}
	res := applyPolicy(snaps, DefaultPolicy, now)
	if n := len(res.Keep); n < 48+28+8+20 || n > 48+30+13+24+10 {
		t.Errorf("kept %d", n)
	}
	if len(res.Keep)+len(res.Remove) != len(snaps) || !res.Keep[0].Time.Equal(now) {
		t.Error("snapshots got lost")
	}
	if res := applyPolicy(snaps, Policy{}, now); len(res.Remove) != 0 {
		t.Error("an empty policy must keep everything")
	}
	// The newest snapshots are all incomplete: the last complete one must stay.
	for i := range 100 {
		snaps[i].Stats.Errors = 1
	}
	res = applyPolicy(snaps, Policy{Last: 1}, now)
	if len(res.Keep) != 2 || res.Keep[1].Partial() {
		t.Errorf("kept %d", len(res.Keep))
	}
	// Computers do not compete with each other.
	res = applyPolicy([]Snapshot{{Time: now, Host: "a"}, {Time: now.Add(-9999 * time.Hour), Host: "b"}}, Policy{Last: 1}, now)
	if len(res.Remove) != 0 {
		t.Error("the only backup of another computer was removed")
	}
}
