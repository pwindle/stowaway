package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestViews(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs Node.js")
	}
	// Node takes .js files for modules only if a package.json says so.
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("static", "js"))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type":"module"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"views_test.mjs", "mock.mjs"} { // so that a change of them undoes a cached result
		if _, err := os.ReadFile(filepath.Join("dev", f)); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command(node, filepath.Join("dev", "views_test.mjs"), dir).CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
