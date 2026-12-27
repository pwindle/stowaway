package web

import (
	"io/fs"
	"testing"
)

func TestFS(t *testing.T) {
	b, err := fs.ReadFile(FS(), "index.html")
	if err != nil || len(b) == 0 {
		t.Fatalf("index.html: %d bytes, %v", len(b), err)
	}
}
