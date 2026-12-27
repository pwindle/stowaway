package repo

import (
	"errors"
	"io/fs"
	"strings"
	"sync"

	"stowaway/internal/ntfs"
)

// FileTables lists folders from the file tables of whole drives, which is much
// faster than asking the system. It may lag some seconds behind and is for
// measuring only: a backup always asks the system. Nil lists nothing by itself.
type FileTables struct {
	drives map[string]*ntfs.Reader // by name, such as C:
	// The table also lists folders that this user may not open, and so cannot back
	// up. Trying each would take long, but there are few different permissions, so
	// one folder is tried for each of them.
	mayOpen sync.Map // permissionID -> error or nil
}

type permissionID struct {
	drive string
	id    uint32
}

// NewFileTables takes the tables by the names of their drives, such as C:.
func NewFileTables(drives map[string]*ntfs.Index) *FileTables {
	t := &FileTables{drives: map[string]*ntfs.Reader{}}
	for d, x := range drives {
		t.drives[strings.ToUpper(d)] = x.Reader()
	}
	return t
}

// Has reports whether the table of a drive is there.
func (t *FileTables) Has(drive string) bool {
	return t != nil && t.drives[strings.ToUpper(drive)] != nil
}

// find returns the table for a native path, and the path within the drive.
func (t *FileTables) find(dir string) (*ntfs.Reader, string, string) {
	if t == nil || len(dir) < 3 || dir[1] != ':' || dir[2] != '\\' {
		return nil, "", ""
	}
	drive := strings.ToUpper(dir[:2])
	return t.drives[drive], drive, dir[2:]
}

// readDir is like the function of that name. What the table does not know for
// sure is left to that.
func (t *FileTables) readDir(dir string) ([]*fsEntry, error) {
	r, drive, path := t.find(dir)
	if r == nil {
		return readDir(dir)
	}
	list, ok := r.List(path)
	if !ok {
		return readDir(dir)
	}
	out := make([]*fsEntry, len(list))
	for i, e := range list {
		if e.Tag&0xFFFF0FFF == tagCloud { // only the system knows whether these are on this computer
			return readDir(dir)
		}
		out[i] = tableEntry(e)
	}
	key := permissionID{drive, r.Permissions(path)}
	known, seen := t.mayOpen.Load(key)
	if !seen || key.id == 0 {
		var err error
		if err = openDir(dir); err != nil && !errors.Is(err, fs.ErrPermission) {
			return readDir(dir) // it is gone, or something else is odd
		}
		known = err
		t.mayOpen.Store(key, err)
	}
	if err, _ := known.(error); err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, &fs.PathError{Op: "open", Path: dir, Err: err}
	}
	return out, nil
}

const tagCloud = 0x9000001A // the four bits masked above vary
