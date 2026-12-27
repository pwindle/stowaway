package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"stowaway/internal/ntfs"
	"stowaway/internal/ntfs/ntfstest"
)

func TestFastUsage(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	supported, elevated, ask := tablesSupported, tablesElevated, tablesAsk
	defer func() { tablesSupported, tablesElevated, tablesAsk = supported, elevated, ask }()
	tablesElevated = func() bool { return false }
	tablesSupported = func(string) bool { return false }
	a, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	sources := []string{src}
	usage := func(fast bool) *Usage {
		t.Helper()
		u, err := a.Usage(t.Context(), sources, nil, fast, nil)
		if err != nil || u.Bytes != 100 {
			t.Fatal(u, err)
		}
		return u
	}
	if u := usage(true); u.Fast || u.FastError == "" || a.CanScanFast(sources) {
		t.Errorf("%+v", u)
	}
	if runtime.GOOS != "windows" {
		return
	}
	asked := 0
	tablesSupported = func(string) bool { return true }
	tablesAsk = func(context.Context, []string) (map[string]*ntfs.Index, error) { asked++; return nil, ntfs.ErrDeclined }
	if u := usage(false); u.Fast || u.FastError != "" || asked != 0 {
		t.Errorf("asked without a reason: %+v", u)
	}
	if u := usage(true); u.Fast || u.FastError != ntfs.ErrDeclined.Error() || asked != 1 {
		t.Errorf("%+v", u)
	}
	tablesAsk = func(ctx context.Context, drives []string) (map[string]*ntfs.Index, error) {
		asked++
		x, err := ntfs.Read(ctx, bytes.NewReader(ntfstest.Of(t, src)))
		return map[string]*ntfs.Index{drives[0]: x}, err
	}
	// What follows a scan uses what it read, but a new scan reads again.
	for i, fast := range []bool{true, false, false, true, false} {
		if u := usage(fast); !u.Fast || u.FastError != "" || asked != 2+i/3 {
			t.Errorf("%d: %+v, asked %d times", i, u, asked)
		}
	}
	a.ForgetFastScan()
	if u := usage(false); u.Fast || asked != 3 {
		t.Errorf("not the normal scan: %+v", u)
	}
}
