// Package ntfstest makes small images of NTFS drives, for tests.
package ntfstest

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

const (
	cluster = 4096
	record  = 1024
	root    = 5
	seq     = 3 // of all records
	// Marks where the sectors of a record end.
	usn = 0x1234
)

// Name is one place where a file is listed.
type Name struct {
	Parent uint32
	Name   string
	Short  bool // for DOS
}

// File is a file or folder. Its record number is its place in the list, from 16 on.
type File struct {
	Names     []Name
	Dir       bool
	Size      int64
	Attrs     uint32
	Tag       uint32 // of a reparse point
	Security  uint32
	Modified  time.Time
	Deleted   bool
	Split     bool // most is in a second record, as for files with many attributes
	Torn      bool // the record is half written
	Resident  bool // the content is in the record
	StreamToo bool // it has a second, named stream
}

func filetime(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano()/100 + 116444736000000000)
}

var le = binary.LittleEndian

func resident(kind uint32, value []byte) []byte {
	n := (24 + len(value) + 7) &^ 7
	b := make([]byte, n)
	le.PutUint32(b, kind)
	le.PutUint32(b[4:], uint32(n))
	le.PutUint32(b[16:], uint32(len(value)))
	le.PutUint16(b[20:], 24)
	copy(b[24:], value)
	return b
}

// Run is a piece of a file: so many clusters from one of the drive.
type Run struct{ Count, Cluster int64 }

func nonresident(kind uint32, name string, first, size int64, runs []Run) []byte {
	b := make([]byte, 64)
	le.PutUint32(b, kind)
	b[8] = 1
	b[9] = byte(len(name))
	le.PutUint16(b[10:], 64)
	for _, u := range utf16.Encode([]rune(name)) {
		b = le.AppendUint16(b, u)
	}
	le.PutUint16(b[32:], uint16(len(b)))
	le.PutUint64(b[16:], uint64(first))
	le.PutUint64(b[48:], uint64(size))
	at := int64(0)
	for _, r := range runs {
		b = append(b, 0x44)
		b = le.AppendUint32(b, uint32(r.Count))
		b = le.AppendUint32(b, uint32(int32(r.Cluster-at)))
		at = r.Cluster
	}
	b = append(b, 0)
	for len(b)%8 != 0 {
		b = append(b, 0)
	}
	le.PutUint32(b[4:], uint32(len(b)))
	return b
}

func makeRecord(flags uint16, base uint64, attrs ...[]byte) []byte {
	b := make([]byte, record)
	copy(b, "FILE")
	le.PutUint16(b[4:], 48)
	le.PutUint16(b[6:], record/512+1)
	le.PutUint16(b[16:], seq)
	le.PutUint16(b[20:], 56)
	le.PutUint16(b[22:], flags)
	le.PutUint64(b[32:], base)
	at := 56
	for _, a := range attrs {
		at += copy(b[at:], a)
	}
	if at > record-8 {
		panic("the record is full")
	}
	le.PutUint32(b[at:], 0xFFFFFFFF)
	le.PutUint16(b[48:], usn)
	for i := 1; i <= record/512; i++ {
		end := b[i*512-2:]
		copy(b[48+2*i:], end[:2])
		le.PutUint16(end, usn)
	}
	return b
}

func ref(n uint32) uint64 { return seq<<48 | uint64(n) }

func (f *File) records(own uint32) (main, more []byte) {
	std := make([]byte, 72)
	t := filetime(f.Modified)
	le.PutUint64(std, t)
	le.PutUint64(std[8:], t)
	le.PutUint64(std[16:], t)
	attrs := f.Attrs
	if f.Tag != 0 {
		attrs |= 0x400
	}
	le.PutUint32(std[32:], attrs)
	le.PutUint32(std[52:], f.Security)
	var rest [][]byte
	for _, n := range f.Names {
		u := utf16.Encode([]rune(n.Name))
		v := make([]byte, 66)
		le.PutUint64(v, ref(n.Parent))
		v[64], v[65] = byte(len(u)), 1
		if n.Short {
			v[65] = 2
		}
		for _, c := range u {
			v = le.AppendUint16(v, c)
		}
		rest = append(rest, resident(0x30, v))
	}
	if !f.Dir {
		if f.Resident {
			rest = append(rest, resident(0x80, make([]byte, f.Size)))
		} else {
			rest = append(rest, nonresident(0x80, "", 0, f.Size, []Run{{1, 1}}))
		}
		if f.StreamToo {
			rest = append(rest, nonresident(0x80, "extra", 0, 1<<40, []Run{{1, 1}}))
		}
	}
	if f.Tag != 0 {
		v := make([]byte, 16)
		le.PutUint32(v, f.Tag)
		rest = append(rest, resident(0xC0, v))
	}
	flags := uint16(1)
	if f.Dir {
		flags |= 2
	}
	if f.Deleted {
		flags &^= 1
	}
	if f.Split {
		main = makeRecord(flags, 0, resident(0x10, std))
		more = makeRecord(1, ref(own), rest...)
	} else {
		main = makeRecord(flags, 0, append([][]byte{resident(0x10, std)}, rest...)...)
	}
	if f.Torn {
		main[1022]++
	}
	return main, more
}

// Image makes a drive with files. Its table is in pieces, and the list of those
// is itself spread over two records. rootSecurity is of the root folder.
func Image(files []File, rootSecurity uint32) []byte {
	table := make([][]byte, 16)
	std := make([]byte, 72)
	le.PutUint32(std[32:], 6)
	le.PutUint32(std[52:], rootSecurity)
	for i := range table {
		table[i] = makeRecord(1, 0, resident(0x10, std), resident(0x80, nil))
	}
	table[root] = makeRecord(3, 0, resident(0x10, std))
	var more [][]byte
	for i := range files {
		m, x := files[i].records(uint32(16 + i))
		table = append(table, m)
		if x != nil {
			more = append(more, x)
		}
	}
	table = append(table, more...)
	for len(table)%4 != 0 || len(table) < 32 { // whole clusters
		table = append(table, make([]byte, record))
	}
	// Clusters 4 to 7, then the rest backwards in two pieces with a gap.
	n := int64(len(table) / 4)
	pieces := []Run{{4, 4}}
	if half := (n - 4) / 2; half > 0 {
		pieces = append(pieces, Run{half, 20 + n})
		pieces = append(pieces, Run{n - 4 - half, 10})
	} else {
		pieces = append(pieces, Run{n - 4, 10})
	}
	listAt := int64(9)
	list := make([]byte, 64)
	for i, e := range []struct {
		first int64
		rec   uint32
	}{{0, 0}, {4, 15}} {
		b := list[32*i:]
		le.PutUint32(b, 0x80)
		le.PutUint16(b[4:], 32)
		le.PutUint64(b[8:], uint64(e.first))
		le.PutUint64(b[16:], ref(e.rec))
	}
	table[0] = makeRecord(1, 0, resident(0x10, std), nonresident(0x20, "", 0, int64(len(list)), []Run{{1, listAt}}),
		nonresident(0x80, "", 0, int64(len(table))*record, pieces[:1]))
	table[15] = makeRecord(1, ref(0), nonresident(0x80, "", 4, 0, pieces[1:]))

	img := make([]byte, (20+2*n+4)*cluster)
	copy(img[3:], "NTFS    ")
	le.PutUint16(img[11:], 512)
	img[13] = cluster / 512
	le.PutUint64(img[48:], 4)
	img[64] = 0xF6 // 2^10 bytes
	copy(img[listAt*cluster:], list)
	at := 0
	for _, p := range pieces {
		for c := range p.Count {
			for i := range int64(4) {
				copy(img[(p.Cluster+c)*cluster+i*record:], table[at])
				at++
			}
		}
	}
	return img
}

// Of makes the image of a drive that holds the folder dir as it is now.
func Of(t testing.TB, dir string) []byte {
	t.Helper()
	security := map[bool]uint32{true: 300, false: 301} // of folders and files
	var files []File
	at := uint32(root)
	path := strings.Trim(filepath.ToSlash(dir[len(filepath.VolumeName(dir)):]), "/")
	for _, name := range strings.Split(path, "/") {
		files = append(files, File{Names: []Name{{Parent: at, Name: name}}, Dir: true, Security: security[true]})
		at = uint32(15 + len(files))
	}
	number := map[string]uint32{dir: at}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		i, err := os.Lstat(p)
		if err != nil {
			return err
		}
		f := File{Names: []Name{{Parent: number[filepath.Dir(p)], Name: d.Name()}}, Dir: d.IsDir(), Security: security[d.IsDir()], Modified: i.ModTime()}
		if !f.Dir {
			f.Attrs = 0x40020 // with extended attributes, as Windows gives to programs
			f.Size = i.Size()
		}
		files = append(files, f)
		number[p] = uint32(15 + len(files))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return Image(files, 299)
}
