package repo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// agree checks that relying on the listing changes nothing, and that the
// measurement leaves out the same as Scan does. That is not exact for groups that
// overlap with somebody's own exceptions, so it is not asked for then.
func agree(t *testing.T, o BackupOptions, tables bool) *Usage {
	t.Helper()
	var u *Usage
	var err error
	if tables {
		u, err = measureBothWays(t, o, 1)
	} else {
		u, err = MeasureUsage(t.Context(), o, 1)
	}
	if err != nil {
		t.Fatal(err)
	}
	testMarkersFirst = true
	slow, err := MeasureUsage(t.Context(), o, 1)
	testMarkersFirst = false
	a, _ := json.Marshal(slow)
	b, _ := json.Marshal(u)
	if err != nil || !bytes.Equal(a, b) {
		t.Errorf("looking first: %d files, %d bytes, %d errors; relying on the listing: %d, %d, %d (%v)",
			slow.Files, slow.Bytes, slow.Errors, u.Files, u.Bytes, u.Errors, err)
	}
	all := strings.Join(o.Excludes, "\n")
	if strings.Contains(all, "!") && strings.Contains(all, GroupPrefix) {
		return u
	}
	st := must(Scan(t.Context(), o))
	if st.Files != u.Files || st.Bytes != u.Bytes || st.Errors != u.Errors {
		t.Errorf("a backup has %d files, %d bytes, %d errors; the measurement %d, %d, %d",
			st.Files, st.Bytes, st.Errors, u.Files, u.Bytes, u.Errors)
	}
	return u
}

func TestMarkersInUsage(t *testing.T) {
	src := t.TempDir()
	size := 1 // each file counts for a different bit
	put := func(name, content string) {
		if content == "" {
			content = string(make([]byte, size))
			size *= 2
		}
		write(t, filepath.Join(src, filepath.FromSlash(name)), []byte(content))
	}
	put("CACHEDIR.TAG", cacheTag) // of the source itself, which counts anyway
	put("plain/a", "")            // 1
	put("cache/deep/b", "")       // 2
	put("cache/CACHEDIR.TAG", cacheTag)
	put("lower/c", "") // 4
	put("lower/cachedir.tag", cacheTag)
	put("fake/d", "") // 8
	put("fake/CACHEDIR.TAG", "not one")
	put("dest/e", "") // 16
	put("dest/"+localMarker, "x")
	put("folder/CACHEDIR.TAG/f", "") // 32
	put("destfolder/"+localMarker+"/g", "")
	put("g/steamapps/common/Game/Saves/h", "") // kept, although in a group
	put("g/steamapps/common/Cache/Saves/i", "")
	put("g/steamapps/common/Cache/CACHEDIR.TAG", cacheTag)
	but := func(path string) string { return "!" + must(SnapshotPath(src)) + "/" + path }
	base := BackupOptions{Sources: []string{src}}
	for _, ex := range [][]string{nil, {"group:games"}, {"plain/"}, {"plain/", "cache/", but("cache/deep/")}, {"g/", but("g/steamapps/common/Cache/Saves/")}, {"dest/", but("dest/")}} {
		for _, plain := range []bool{false, true} {
			o := base
			o.Excludes, o.NoDefaultExcludes = ex, plain
			agree(t, o, true)
		}
	}
	u := agree(t, base, true)
	tags := int64(len(cacheTag) + len("not one"))
	want := int64(1+8+32+128) + tags
	if runtime.GOOS == "linux" {
		want += 4 + int64(len(cacheTag)) // another name there
	}
	if u.Bytes != want {
		t.Errorf("%d bytes, not %d", u.Bytes, want)
	}

	// A marker counts even in a folder that cannot be listed.
	put("locked/CACHEDIR.TAG", cacheTag)
	put("shut/z", "")
	for _, name := range []string{"locked", "shut"} {
		dir := filepath.Join(src, name)
		if runtime.GOOS == "windows" {
			who := os.Getenv("USERNAME")
			if out, err := exec.Command("icacls", dir, "/deny", who+":(RD)").CombinedOutput(); err != nil {
				t.Skipf("icacls: %v %s", err, out)
			}
			t.Cleanup(func() { exec.Command("icacls", dir, "/remove:d", who).Run() })
		} else {
			os.Chmod(dir, 0o300)
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
		}
		if _, err := readDir(dir); err == nil {
			t.Skip("this user can list everything")
		}
	}
	if u := agree(t, base, false); u.Errors != 1 || u.Bytes != want {
		t.Errorf("%d errors, %d bytes", u.Errors, u.Bytes)
	}
}

// Random trees full of markers, groups, and exceptions.
func TestMarkersRandomly(t *testing.T) {
	r := rand.New(rand.NewPCG(26, 12))
	pick := func(s []string) string { return s[r.IntN(len(s))] }
	folders := []string{"a", "b", "Saves", "steamapps", "common", "node_modules", "cache", "Foo"}
	files := []string{"x.txt", "m.gguf", "game.sav", "CACHEDIR.TAG", "CacheDir.Tag", localMarker, "package.json", "trainer_state.json"}
	rules := []string{"group:games", "group:build", "group:ai_models", "a/", "!a/b/", "!steamapps/common/", "!cache/Foo/", "*.txt", "cache/", "group:caches"}
	for round := range 60 {
		src := t.TempDir()
		for range 60 {
			dir := src
			for range r.IntN(6) {
				dir = filepath.Join(dir, pick(folders))
			}
			name, content := pick(files), make([]byte, 1+r.IntN(5000))
			if len(name) == len(cacheMarker) && r.IntN(4) > 0 {
				content = []byte(cacheTag)
			}
			write(t, filepath.Join(dir, name), content)
		}
		o := BackupOptions{Sources: []string{src}, NoDefaultExcludes: r.IntN(4) == 0}
		for range r.IntN(5) {
			rule := pick(rules)
			if rule[0] == '!' {
				rule = "!" + must(SnapshotPath(src)) + "/" + rule[1:]
			}
			o.Excludes = append(o.Excludes, rule)
		}
		if agree(t, o, true); t.Failed() {
			t.Fatal(fmt.Sprint("round ", round, " with ", o.Excludes))
		}
	}
}
