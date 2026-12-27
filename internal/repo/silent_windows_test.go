package repo

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"stowaway/internal/storage"
)

// A photo changes although nothing wrote to it, as on a failing disk.
func TestSilentChange(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	src := t.TempDir()
	photo, program := filepath.Join(src, "photo.jpg"), filepath.Join(src, "data.db")
	for _, f := range []string{photo, program} {
		write(t, f, random(50_000, 1))
		forge(t, f, func() {}, -3*24*3600)
	}
	backup(t, r, src)
	for _, f := range []string{photo, program} {
		data := random(50_000, 1)
		data[777] ^= 1
		forge(t, f, func() {
			if err := os.WriteFile(f, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}, 0)
	}
	if s := backup(t, r, src); s.Stats.FilesUnchanged != 2 {
		t.Fatalf("the scenario is broken: %+v", s.Stats)
	}
	s := must(r.Backup(ctx, BackupOptions{Sources: []string{src}, NoDefaultExcludes: true, Host: "test", ForceRehash: true}))
	if s.Stats.FilesChanged != 2 || s.Stats.Silent != 1 || len(s.Silent) != 1 || s.Silent[0] != photo {
		t.Errorf("%+v %v", s.Stats, s.Silent)
	}
}

// forge gives a file after a change the times it had before, plus some seconds.
func forge(t *testing.T, path string, change func(), seconds int64) {
	t.Helper()
	info := func(set bool, times *[5]int64) {
		p, _ := windows.UTF16PtrFromString(path)
		h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 7, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		b := (*byte)(unsafe.Pointer(times))
		if set {
			err = windows.SetFileInformationByHandle(h, windows.FileBasicInfo, b, uint32(unsafe.Sizeof(*times)))
		} else {
			err = windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, b, uint32(unsafe.Sizeof(*times)))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var times [5]int64
	info(false, &times)
	change()
	for i := range 4 {
		times[i] += seconds * 1e7
	}
	info(true, &times)
}
