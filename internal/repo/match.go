package repo

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// NewMatcher returns a function that says whether the options alone make a backup
// skip a file, given by its native path: because of the excludes, or because it
// is not in the sources, if there are any. It does not look at the disk, so it
// also works for files that are long gone, but does not see what is beside them. It is safe for concurrent use.
func NewMatcher(o BackupOptions) (func(file string) bool, error) {
	ex, err := newExcluder(o)
	if err != nil {
		return nil, err
	}
	ex.marks, ex.cacheDirs = false, false
	var sources []string
	for _, s := range o.Sources {
		snap, err := SnapshotPath(filepath.Clean(s))
		if err != nil {
			return nil, err
		}
		sources = append(sources, ex.fold(strings.TrimSuffix(snap, "/"))+"/")
	}
	// place is what is known about a folder: left out, or searched for exceptions.
	type place struct {
		out  bool
		sift *keepSet
	}
	inside := func(snap string) bool {
		if len(sources) == 0 {
			return true
		}
		snap = ex.fold(snap) + "/"
		return slices.ContainsFunc(sources, func(s string) bool { return strings.HasPrefix(snap, s) })
	}
	var known sync.Map // folder in snapshot form -> place
	var folder func(snap string) place
	folder = func(snap string) place {
		if snap == "/" || snap == "." {
			return place{}
		}
		if v, ok := known.Load(snap); ok {
			return v.(place)
		}
		p := folder(path.Dir(snap))
		if !p.out {
			why, sift := ex.enter(p.sift, nil, "", snap, path.Base(snap), true)
			p = place{why != "", sift}
		}
		known.Store(snap, p)
		return p
	}
	return func(file string) bool {
		snap, err := SnapshotPath(filepath.Clean(file))
		if err != nil {
			return false
		}
		if !inside(snap) {
			return true
		}
		p := folder(path.Dir(snap))
		if p.out {
			return true
		}
		why, _ := ex.enter(p.sift, nil, "", snap, path.Base(snap), false)
		return why != ""
	}, nil
}
