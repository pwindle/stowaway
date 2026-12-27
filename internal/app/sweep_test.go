package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSweepTemps(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	for name, aged := range map[string]bool{
		"state.json.tmp-0123456789abcdef": true, "state.json.tmp-1123456789abcdef": false,
		"state.json": true, "notes.tmp-mine": true,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if aged {
			os.Chtimes(p, old, old)
		}
	}
	sweepTemps(dir)
	left, _ := os.ReadDir(dir)
	if len(left) != 3 || left[0].Name() != "notes.tmp-mine" || left[1].Name() != "state.json" || left[2].Name() != "state.json.tmp-1123456789abcdef" {
		t.Error(left)
	}
}
