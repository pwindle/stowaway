package repo

import (
	"testing"

	"golang.org/x/sys/windows"
)

// makeUnreadable opens a file without sharing, as Outlook does with its data.
func makeUnreadable(t *testing.T, path string) func() {
	p, _ := windows.UTF16PtrFromString(path)
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { windows.CloseHandle(h) }
}
