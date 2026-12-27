package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"stowaway/internal/ntfs"
	"stowaway/internal/repo"
)

// tablesLast is for how long the file tables of the drives are used again, so
// that trying out what to leave out neither asks nor waits every time.
const tablesLast = 10 * time.Minute

// fastTables holds the file tables of the drives for a while. They take some
// hundred megabytes of memory.
type fastTables struct {
	asking sync.Mutex // one question at a time

	mu     sync.Mutex
	tables *repo.FileTables
	forget *time.Timer
}

// Replaced in tests.
var (
	tablesSupported = ntfs.Supported
	tablesElevated  = ntfs.Elevated
	tablesAsk       = ntfs.Ask
	tablesOpen      = ntfs.Open
)

// fastDrives are the drives of sources whose file table can be read.
func fastDrives(sources []string) (out []string) {
	for _, s := range sources {
		d := strings.ToUpper(filepath.VolumeName(filepath.Clean(s)))
		if !slices.Contains(out, d) && tablesSupported(d) {
			out = append(out, d)
		}
	}
	return out
}

// CanScanFast reports whether Usage can be fast for one of the sources.
func (a *App) CanScanFast(sources []string) bool { return len(fastDrives(sources)) > 0 }

// ForgetFastScan makes the next Usage look through the folders again.
func (a *App) ForgetFastScan() {
	a.fast.mu.Lock()
	defer a.fast.mu.Unlock()
	a.fast.tables = nil
}

func (f *fastTables) held(drives []string) *repo.FileTables {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range drives {
		if !f.tables.Has(d) {
			return nil
		}
	}
	return f.tables
}

// get returns the tables for sources. It reads them if that was asked for, or if
// it is possible without asking the user. Without tables, err says why.
func (f *fastTables) get(ctx context.Context, sources []string, wanted bool) (*repo.FileTables, error) {
	drives := fastDrives(sources)
	if len(drives) == 0 {
		if wanted {
			return nil, errors.New("the file table can only be read of Windows drives formatted with NTFS")
		}
		return nil, nil
	}
	// Whoever asks for a scan wants to see what is there now. The other calls
	// only follow a choice of what to leave out, and use what was read before.
	if !wanted {
		if t := f.held(drives); t != nil || !tablesElevated() {
			return t, nil
		}
	}
	f.asking.Lock()
	defer f.asking.Unlock()
	if t := f.held(drives); t != nil && !wanted {
		return t, nil
	}
	got := map[string]*ntfs.Index{}
	var err error
	if tablesElevated() {
		for _, d := range drives {
			x, e := tablesOpen(ctx, d)
			if e != nil {
				err = e
				continue
			}
			got[d] = x
		}
	} else {
		got, err = tablesAsk(ctx, drives)
	}
	if len(got) == 0 {
		return nil, err
	}
	t := repo.NewFileTables(got)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forget != nil {
		f.forget.Stop()
	}
	f.tables = t
	f.forget = time.AfterFunc(tablesLast, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.tables == t {
			f.tables = nil
		}
	})
	return t, nil
}
