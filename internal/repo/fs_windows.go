package repo

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"stowaway/internal/ntfs"
)

const (
	attrRecallOnOpen = 0x00040000
	attrRecallOnData = 0x00400000
	restorableAttrs  = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM |
		windows.FILE_ATTRIBUTE_ARCHIVE | windows.FILE_ATTRIBUTE_NOT_CONTENT_INDEXED

	tagAppExecLink = 0x8000001B
	tagAFUnix      = 0x80000023
	tagLxFirst     = 0x80000024 // WSL FIFO, character and block devices
	tagLxLast      = 0x80000026
	nameSurrogate  = 0x20000000 // the entry stands for something else
)

// longPath lifts the 260 character limit for direct system calls.
func longPath(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\`):
		return p
	case strings.HasPrefix(p, `\\`):
		return `\\?\UNC\` + p[2:]
	}
	return `\\?\` + p
}

func filetime(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	const epoch = 116444736000000000 // 1601 to 1970 in 100 ns units
	v -= epoch
	return time.Unix(v/1e7, v%1e7*100)
}

// listingsLag says whether a directory listing can be older than its files. NTFS
// updates the listing when a writer closes the file, so a database that stays
// open looks unchanged there, and so does a file written through another of its
// hard links. Only the file itself knows.
const listingsLag = true

// readDir uses the call that also reports each file's change time and ID.
// Win32's plain listing omits the change time, and without it an edit that
// restores the modification time (as VeraCrypt does) would go unnoticed.
func readDir(dir string) ([]*fsEntry, error) {
	p, err := windows.UTF16PtrFromString(longPath(dir))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: err}
	}
	defer windows.CloseHandle(h)
	var out []*fsEntry
	store := make([]uint64, 8<<10) // 64 KiB, 8-byte aligned as the call requires
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&store[0])), len(store)*8)
	class := uint32(windows.FileIdBothDirectoryRestartInfo)
	for {
		err := windows.GetFileInformationByHandleEx(h, class, &buf[0], uint32(len(buf)))
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return out, nil
		}
		if err != nil {
			if class == windows.FileIdBothDirectoryRestartInfo && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				return listSlowly(dir) // some network file systems do not support it
			}
			return nil, &fs.PathError{Op: "readdir", Path: dir, Err: err}
		}
		class = windows.FileIdBothDirectoryInfo
		for b := buf; ; {
			u32 := func(o int) uint32 { return binary.LittleEndian.Uint32(b[o:]) }
			i64 := func(o int) int64 { return int64(binary.LittleEndian.Uint64(b[o:])) }
			n := int(u32(60))
			u := make([]uint16, n/2)
			for i := range u {
				u[i] = binary.LittleEndian.Uint16(b[104+2*i:])
			}
			if name := syscall.UTF16ToString(u); name != "." && name != ".." {
				attrs, tag := u32(56), uint32(0)
				if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
					tag = u32(64) // this field holds the reparse tag for reparse points
				}
				out = append(out, winEntry(name, attrs, tag, i64(40), i64(24), i64(32), i64(8), uint64(i64(96))))
			}
			next := u32(0)
			if next == 0 {
				break
			}
			b = b[next:]
		}
	}
}

func tableEntry(e ntfs.Entry) *fsEntry {
	return winEntry(e.Name, e.Attrs, e.Tag, e.Size, e.Modified, e.Changed, e.Created, e.ID)
}

// openDir finds out whether a folder can be listed.
func openDir(dir string) error {
	p, err := windows.UTF16PtrFromString(longPath(dir))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	return windows.CloseHandle(h)
}

func winEntry(name string, attrs, tag uint32, size, mtime, ctime, btime int64, inode uint64) *fsEntry {
	e := &fsEntry{name: name, size: size, mtime: filetime(mtime), ctime: filetime(ctime), btime: filetime(btime),
		attrs: attrs & restorableAttrs, inode: inode, mode: 0o666,
		cloud: attrs&(attrRecallOnOpen|attrRecallOnData|windows.FILE_ATTRIBUTE_OFFLINE) != 0}
	link := attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	switch {
	case link && (tag == windows.IO_REPARSE_TAG_SYMLINK || tag == windows.IO_REPARSE_TAG_MOUNT_POINT):
		e.typ = TypeSymlink
	case link && (tag&nameSurrogate != 0 || tag == tagAppExecLink || tag == tagAFUnix || tag >= tagLxFirst && tag <= tagLxLast):
		e.typ = TypeOther // app aliases, sockets, WSL specials: they have no content to read
	case attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
		e.typ, e.mode = TypeDir, 0o777
	case attrs&windows.FILE_ATTRIBUTE_DEVICE != 0:
		e.typ = TypeOther
	default: // includes OneDrive, deduplicated, and compressed files: they read normally
		e.typ = TypeFile
	}
	if attrs&windows.FILE_ATTRIBUTE_READONLY != 0 {
		e.mode &^= 0o222
	}
	return e
}

// listSlowly lists a directory with one stat per entry.
func listSlowly(dir string) ([]*fsEntry, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]*fsEntry, 0, len(des))
	for _, d := range des {
		e, err := statEntry(filepath.Join(dir, d.Name()), false)
		if err != nil { // perhaps vanished since the listing; the caller finds out
			e = &fsEntry{name: d.Name(), typ: typeOf(d.Type()), err: err}
		}
		out = append(out, e)
	}
	return out, nil
}

func statEntry(path string, follow bool) (*fsEntry, error) {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !follow {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	return describeHandle(h, path)
}

func describe(f *os.File) (*fsEntry, error) { return describeHandle(windows.Handle(f.Fd()), f.Name()) }

// describeHandle leaves the inode empty: only listings report it reliably.
func describeHandle(h windows.Handle, path string) (*fsEntry, error) {
	var basic struct {
		created, accessed, written, changed int64
		attrs, _                            uint32
	}
	var std struct {
		allocated, size int64
		links           uint32
		deleting, dir   bool
		_               [2]byte
	}
	var tag struct{ attrs, tag uint32 }
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileStandardInfo, (*byte)(unsafe.Pointer(&std)), uint32(unsafe.Sizeof(std))); err != nil {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if basic.attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		if windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tag)), uint32(unsafe.Sizeof(tag))) != nil {
			tag.tag = 0
		}
	}
	return winEntry(filepath.Base(path), basic.attrs, tag.tag, std.size, basic.written, basic.changed, basic.created, 0), nil
}

// openForRead lets other programs keep writing, renaming, and deleting the file.
func openForRead(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_SEQUENTIAL_SCAN|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// makeWritable clears the read-only attribute, which blocks replacing a file.
func makeWritable(path string) {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return
	}
	if a, err := windows.GetFileAttributes(p); err == nil && a&windows.FILE_ATTRIBUTE_READONLY != 0 {
		_ = windows.SetFileAttributes(p, a&^windows.FILE_ATTRIBUTE_READONLY)
	}
}

// applyMeta restores times and attributes of a file or directory.
func applyMeta(path string, n *node) error {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &fs.PathError{Op: "set times", Path: path, Err: err}
	}
	toFT := func(s stamp) *windows.Filetime {
		if s == (stamp{}) {
			return nil
		}
		v := s[0]*1e7 + s[1]/100 + 116444736000000000
		if v <= 0 {
			return nil
		}
		return &windows.Filetime{LowDateTime: uint32(v), HighDateTime: uint32(v >> 32)}
	}
	err = windows.SetFileTime(h, toFT(n.BTime), nil, toFT(n.MTime))
	windows.CloseHandle(h)
	if err != nil {
		return &fs.PathError{Op: "set times", Path: path, Err: err}
	}
	attrs := n.Attrs & restorableAttrs
	if n.Attrs == 0 && n.Mode&0o222 == 0 && n.Mode != 0 { // from a Unix snapshot
		attrs |= windows.FILE_ATTRIBUTE_READONLY
	}
	if attrs != 0 && attrs != windows.FILE_ATTRIBUTE_ARCHIVE {
		if err := windows.SetFileAttributes(p, attrs); err != nil {
			return &fs.PathError{Op: "set attributes", Path: path, Err: err}
		}
	}
	return nil
}

func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED) // exists, but is not ours
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == 259 // STILL_ACTIVE
}

// sameFile compares paths the way the file system does.
func samePath(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }
