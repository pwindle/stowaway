package server

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type dirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

type dirListing struct {
	Path    string     `json:"path"`
	Parent  string     `json:"parent"` // "": the list of drives, or nothing above
	Entries []dirEntry `json:"entries"`
}

// listDir serves the folder picker: names and sizes, never contents.
func (s *Server) listDir(w http.ResponseWriter, r *http.Request) (any, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		if drives, ok := driveRoots(); ok {
			res := dirListing{Entries: []dirEntry{}}
			for _, d := range drives {
				res.Entries = append(res.Entries, dirEntry{Name: d, Path: d, Dir: true})
			}
			return res, nil
		}
		p = "/"
	}
	// \\?\ and \\.\ reach devices and pipes.
	slashed := filepath.ToSlash(p)
	if !filepath.IsAbs(p) || strings.ContainsRune(p, 0) ||
		strings.HasPrefix(slashed, "//?") || strings.HasPrefix(slashed, "//.") {
		return nil, badRequest("path must be a full path to a folder.")
	}
	p = filepath.Clean(p)
	info, err := os.Stat(p)
	if err != nil {
		return nil, dirError(err)
	}
	if !info.IsDir() {
		return nil, badRequest("This is not a folder.")
	}
	found, err := os.ReadDir(p)
	if err != nil && len(found) == 0 {
		return nil, dirError(err)
	}
	res := dirListing{Path: p, Entries: []dirEntry{}}
	if parent := filepath.Dir(p); parent != p {
		res.Parent = parent
	}
	for _, f := range found {
		e := dirEntry{Name: f.Name(), Path: filepath.Join(p, f.Name()), Dir: f.IsDir()}
		info, err := f.Info()
		if f.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 { // links and junctions
			if target, terr := os.Stat(e.Path); terr == nil {
				info, err, e.Dir = target, nil, target.IsDir()
			}
		}
		if err == nil && !e.Dir {
			e.Size = info.Size()
		}
		res.Entries = append(res.Entries, e)
	}
	slices.SortFunc(res.Entries, func(a, b dirEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return res, nil
}

func dirError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return notFound("This folder does not exist.")
	case errors.Is(err, fs.ErrPermission):
		return &apiError{http.StatusForbidden, "bad_request", "You do not have permission to open this folder."}
	}
	return badRequest("This folder cannot be read.")
}
