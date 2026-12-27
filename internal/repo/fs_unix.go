//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"stowaway/internal/ntfs"
)

// listingsLag says whether a directory listing can be older than its files.
const listingsLag = false

func readDir(dir string) ([]*fsEntry, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]*fsEntry, 0, len(des))
	for _, d := range des {
		fi, err := d.Info()
		if err != nil { // perhaps vanished since the listing; the caller finds out
			out = append(out, &fsEntry{name: d.Name(), typ: typeOf(d.Type()), err: err})
			continue
		}
		out = append(out, entryFromInfo(fi))
	}
	return out, nil
}

func statEntry(path string, follow bool) (*fsEntry, error) {
	stat := os.Lstat
	if follow {
		stat = os.Stat
	}
	fi, err := stat(path)
	if err != nil {
		return nil, err
	}
	return entryFromInfo(fi), nil
}

func describe(f *os.File) (*fsEntry, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return entryFromInfo(fi), nil
}

func entryFromInfo(fi fs.FileInfo) *fsEntry {
	e := &fsEntry{name: fi.Name(), typ: typeOf(fi.Mode()), size: fi.Size(), mtime: fi.ModTime(), mode: uint32(fi.Mode().Perm())}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		e.mode = uint32(st.Mode) & 0o7777
		e.uid, e.gid, e.inode = st.Uid, st.Gid, uint64(st.Ino)
		e.ctime = statCtime(st)
	}
	return e
}

func openForRead(path string) (*os.File, error) {
	// O_NONBLOCK: a file swapped for a FIFO after the listing must not hang us.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func makeWritable(string) {}

func applyMeta(path string, n *node) error {
	var errs []error
	owned := false
	if os.Geteuid() == 0 {
		err := os.Lchown(path, int(n.UID), int(n.GID))
		errs, owned = append(errs, err), err == nil
	}
	if n.Mode != 0 {
		// After chown, which clears setuid. A setuid bit must never end up on a
		// file that belongs to someone else than before.
		m := n.Mode & 0o7777
		if !owned {
			m &= 0o777
		}
		errs = append(errs, unix.Chmod(path, m))
	}
	if t := n.MTime.time(); !t.IsZero() {
		errs = append(errs, os.Chtimes(path, t, t))
	}
	return errors.Join(errs...)
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func samePath(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// File tables are of Windows drives, so these are never used.
func tableEntry(e ntfs.Entry) *fsEntry { return &fsEntry{name: e.Name, typ: TypeOther} }
func openDir(dir string) error         { return errors.ErrUnsupported }
