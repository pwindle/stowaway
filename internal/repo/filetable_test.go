package repo

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"runtime"
	"testing"

	"stowaway/internal/ntfs"
	"stowaway/internal/ntfs/ntfstest"
)

func tablesOf(t *testing.T, dir string) *FileTables {
	t.Helper()
	x, err := ntfs.Read(t.Context(), bytes.NewReader(ntfstest.Of(t, dir)))
	if err != nil {
		t.Fatal(err)
	}
	return NewFileTables(map[string]*ntfs.Index{filepath.VolumeName(dir): x})
}

// measureBothWays checks that the file table leads to the same result.
func measureBothWays(t *testing.T, o BackupOptions, least int64) (*Usage, error) {
	t.Helper()
	u, err := MeasureUsage(t.Context(), o, least)
	if err != nil || runtime.GOOS != "windows" || len(o.Sources) != 1 {
		return u, err
	}
	o.Tables = tablesOf(t, o.Sources[0])
	fast, err := MeasureUsage(t.Context(), o, least)
	a, _ := json.Marshal(u)
	b, _ := json.Marshal(fast)
	if err != nil || !bytes.Equal(a, b) {
		at := 0
		for at < min(len(a), len(b)) && a[at] == b[at] {
			at++
		}
		from := max(at-200, 0)
		t.Errorf("%v: with the system\n%s\nwith the file table\n%s", err, a[from:min(at+200, len(a))], b[from:min(at+200, len(b))])
	}
	return u, nil
}

func TestFileTables(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a", "old"), make([]byte, 5))
	write(t, filepath.Join(dir, "gone", "x"), nil)
	tables := tablesOf(t, dir)
	list := func(p string) (string, error) {
		es, err := tables.readDir(p)
		s := ""
		for _, e := range es {
			s += e.name + " "
		}
		return s, err
	}
	// Prove that the table is used, and what it does not know is looked up.
	write(t, filepath.Join(dir, "a", "new"), nil)
	write(t, filepath.Join(dir, "b", "new"), nil)
	if s, err := list(filepath.Join(dir, "a")); s != "old " || err != nil {
		t.Error(s, err)
	}
	if s, err := list(filepath.Join(dir, "b")); s != "new " || err != nil {
		t.Error(s, err)
	}
	if _, err := list(filepath.Join(dir, "none")); err == nil {
		t.Error("a folder that is not there")
	}
	// All folders of the image have the same permissions. Pretend that they forbid it.
	tables.mayOpen.Range(func(k, _ any) bool { tables.mayOpen.Store(k, error(fs.ErrPermission)); return true })
	if s, err := list(filepath.Join(dir, "a")); s != "" || err == nil {
		t.Error("listed a folder that the user may not open", s, err)
	}
	var none *FileTables
	if es, err := none.readDir(dir); len(es) != 3 || err != nil || none.Has("C:") {
		t.Error(es, err)
	}
}
