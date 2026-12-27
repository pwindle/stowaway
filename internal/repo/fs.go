package repo

import (
	"io/fs"
	"time"
)

// Each system provides these functions:
//
//	readDir(dir)             lists a directory
//	statEntry(path, follow)  describes one path, or what a link there points to
//	describe(file)           describes an open file

// fsEntry is what a directory listing says about one entry.
type fsEntry struct {
	name                string
	typ                 string
	size                int64
	mtime, ctime, btime time.Time
	mode, attrs         uint32
	uid, gid            uint32
	inode               uint64
	cloud               bool  // online-only placeholder: reading it would download it
	err                 error // the entry exists, but could not be examined
}

func (e *fsEntry) node() *node {
	n := &node{Type: e.typ, Mode: e.mode, Attrs: e.attrs, UID: e.uid, GID: e.gid,
		MTime: toStamp(e.mtime), CTime: toStamp(e.ctime), BTime: toStamp(e.btime), Inode: e.inode}
	n.setName(e.name)
	switch e.typ {
	case TypeFile:
		n.Size = e.size
	case TypeDir: // only files are compared by these, and they change for no reason of interest
		n.CTime, n.Inode = stamp{}, 0
	}
	return n
}

func typeOf(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return TypeFile
	case m.IsDir():
		return TypeDir
	case m&fs.ModeSymlink != 0:
		return TypeSymlink
	}
	return TypeOther
}
