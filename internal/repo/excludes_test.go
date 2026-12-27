package repo

import (
	"path"
	"path/filepath"
	"regexp"
	"testing"
)

// The quick lookups must decide exactly as one regular expression per pattern.
func TestExcluderAgreesWithPatterns(t *testing.T) {
	patterns := []string{
		"*.iso", "*.tar.gz", "*.", ".cache", "Thumbs.db", "node_modules/", "tmp?", "a*b/", "*cache*", "*.b?k", "straße.txt", "masks",
		"/C/Users/*/Temp/", "/C/data", `D:\big\*.vhdx`, "/**/logs/", "x/y", "x/*/z", "/C/deep/**", "/C/**/end", "go/pkg/mod/", "/C/one/tw?",
	}
	paths := []string{
		"/C/a.iso", "/C/A.ISO", "/C/iso", "/C/.iso", "/C/a.iso.txt", "/C/x.tar.gz", "/C/x.gz", "/C/x.", "/C/x", "/C/.cache", "/C/.Cache/f",
		"/C/thumbs.DB", "/C/p/node_modules", "/C/tmp1", "/C/tmp", "/C/axxb", "/C/ab", "/C/mycache.x", "/C/f.bak", "/C/STRASSE.txt", "/C/STRAßE.TXT",
		"/C/ma\u017f\u212as", "/C/ma\u017fks", "/C/MAS\u212aS", "/C/Users/me/Temp", "/C/Users/me/x/Temp", "/C/Data", "/C/data/x", "/D/big/v.VHDX", "/D/big/x/v.vhdx",
		"/D/logs", "/logs", "/C/x/y", "/x/y", "/C/xx/y", "/C/x/q/z", "/C/x/q/q/z", "/C/deep", "/C/deep/a/b", "/C/end", "/C/a/b/end",
		"/C/me/go/pkg/mod", "/C/me/cargo/pkg/mod", "/C/one/two", "/C/one/twoo", "/C/\xff.iso", "/C/\xff",
	}
	hits := 0
	for _, goos := range []string{"windows", "linux"} {
		for _, text := range append(patterns, defaultExcludes(goos)...) {
			p, err := compilePattern(goos, text)
			if err != nil {
				t.Fatal(err)
			}
			flags := "(?s)"
			if goos == "windows" {
				flags = "(?si)"
			}
			re := regexp.MustCompile(flags + "^(?:" + p.re + ")$")
			e, err := newExcluderFor(goos, BackupOptions{NoDefaultExcludes: true, Excludes: []string{text}})
			if err != nil {
				t.Fatal(err)
			}
			e.marks = false
			for _, snap := range paths {
				for _, dir := range []bool{false, true} {
					subject := snap
					if !p.isPath {
						subject = path.Base(snap)
					}
					want := re.MatchString(subject) && (dir || !p.dirOnly)
					why, sift := e.enter(nil, nil, "", snap, path.Base(snap), dir)
					if got := why != ""; got != want || sift != nil {
						t.Errorf("%s: %q on %q (folder: %v) = %v, want %v", goos, text, snap, dir, got, want)
					}
					if want {
						hits++
					}
				}
			}
		}
	}
	if hits < 80 {
		t.Errorf("only %d matches: the test covers too little", hits)
	}
}

func BenchmarkExcluder(b *testing.B) {
	var all []string
	for _, g := range ExcludeGroups() {
		all = append(all, GroupPrefix+g.ID)
	}
	e, err := newExcluder(BackupOptions{Excludes: all})
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		e.enter(nil, nil, "", "/C/Users/me/Documents/projects/report/final version.docx", "final version.docx", false)
	}
}

func TestMatcherSources(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join(root, "Docs")
	skip, err := NewMatcher(BackupOptions{NoDefaultExcludes: true, Sources: []string{in}, Excludes: []string{"*.iso", "old/"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"Docs/a.txt": false, "Docs/deep/a.txt": false, "Docs/a.iso": true, "Docs/old/a.txt": true, "Docs2/a.txt": true, "a.txt": true,
	} {
		if got := skip(filepath.Join(root, filepath.FromSlash(name))); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
