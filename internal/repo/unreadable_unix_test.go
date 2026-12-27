//go:build unix

package repo

import (
	"os"
	"testing"
)

func makeUnreadable(t *testing.T, path string) func() {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	return func() { os.Chmod(path, 0o644) }
}
