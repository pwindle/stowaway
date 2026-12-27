// Package ntfs lists all files of a Windows drive at once, by reading the
// drive's own table of files (the MFT) from start to end. Asking Windows about
// one folder after the other takes many times longer.
//
// What this takes into account:
//
//   - Windows lets only administrators read a drive like this. A helper process
//     does so after the user has agreed, see helper_windows.go. It opens the drive
//     for reading only, so it cannot damage anything.
//   - The table is read while others change it. Records that are half written are
//     noticed by their check marks and left out, and the newest changes may still
//     be in memory. The result is good for measuring. It must never decide what a
//     backup contains.
//   - It lists files that the user may not open, and which a backup cannot read.
//   - It is untrusted input: a damaged drive must cause an error, not a crash.
package ntfs

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"
)

const (
	rootRecord  = 5
	firstNormal = 16 // records below are the file system's own files
	maxRecords  = 1 << 28

	attrDirectory = 0x10
	// On the drive this says that a file has extended attributes, as most programs
	// do. In what Windows lists, the same bit is for files that are online only.
	attrExtended = 0x40000
	attrView     = 0x10000000

	readers = 4       // at the same time
	piece   = 4 << 20 // what each reads, a multiple of every cluster and record size
)

// Entry is a file or folder as its folder lists it. Times are in units of 100 ns
// since 1601, as Windows counts.
type Entry struct {
	Name                       string
	Attrs, Tag                 uint32 // Tag is that of a reparse point
	Size                       int64
	Modified, Changed, Created int64
	ID                         uint64
}

type file struct {
	size, modified, changed, created int64
	attrs, tag, sec                  uint32 // sec is the ID of the permissions
	seq                              uint16
	used                             bool
}

// link is a name of a file. A file can have several.
type link struct {
	parent, rec uint32
	name        uint32 // where it starts in names
	length      uint16 // in bytes
	seq         uint16 // of the parent
}

// Index is all files of a drive. It is safe for concurrent use.
type Index struct {
	files []file
	links []link   // by parent
	first []uint32 // where the links of a parent start
	names []byte
	// Skipped counts records that could not be read.
	Skipped int64
}

// Files is the number of names on the drive.
func (x *Index) Files() int { return len(x.links) }

type run struct{ start, count, lcn int64 } // in clusters; lcn < 0 is a hole

type volume struct {
	r                       io.ReaderAt
	cluster, record, sector int64
	runs                    []run // of the table
	size                    int64 // of the table in bytes
}

var errBad = errors.New("the file table of the drive cannot be understood")

func u16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func u32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func u64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }

// Read reads the table of the drive r.
func Read(ctx context.Context, r io.ReaderAt) (*Index, error) {
	v, err := openVolume(r)
	if err != nil {
		return nil, err
	}
	return v.index(ctx)
}

func openVolume(r io.ReaderAt) (*volume, error) {
	boot := make([]byte, 4096)
	if _, err := r.ReadAt(boot, 0); err != nil {
		return nil, fmt.Errorf("reading the drive: %w", err)
	}
	if string(boot[3:11]) != "NTFS    " {
		return nil, errors.New("the drive is not formatted with NTFS")
	}
	v := &volume{r: r, sector: int64(u16(boot[11:]))}
	power := func(n byte, unit int64) int64 { // small numbers count units, others are powers of two
		if n < 0x80 {
			return int64(n) * unit
		}
		return 1 << min(256-int(n), 40)
	}
	if boot[13] <= 0x80 {
		v.cluster = int64(boot[13]) * v.sector
	} else {
		v.cluster = power(boot[13], 0) * v.sector
	}
	v.record = power(boot[64], v.cluster)
	two := func(n, least, most int64) bool { return n >= least && n <= most && n&(n-1) == 0 }
	if !two(v.sector, 512, 4096) || !two(v.cluster, 512, 2<<20) || !two(v.record, 1024, 64<<10) {
		return nil, errBad
	}
	lcn := int64(u64(boot[48:]))
	if lcn <= 0 || lcn > 1<<50/v.cluster {
		return nil, errBad
	}

	// The first record describes the table itself.
	size := max(v.record, v.sector)
	b := make([]byte, size)
	if _, err := r.ReadAt(b, lcn*v.cluster); err != nil {
		return nil, fmt.Errorf("reading the drive: %w", err)
	}
	b = b[:v.record]
	if !fixup(b) {
		return nil, errBad
	}
	var list []byte
	eachAttr(b, func(a attr) {
		switch {
		case a.kind == 0x80 && a.unnamed() && a.nonres:
			if a.first() == 0 {
				v.size = a.realSize()
			}
			v.runs = append(v.runs, a.runs()...)
		case a.kind == 0x20 && !a.nonres:
			list = a.value()
		case a.kind == 0x20:
			n := a.realSize()
			if n <= 0 || n > 1<<20 {
				return
			}
			whole := make([]byte, (n+v.cluster-1)/v.cluster*v.cluster)
			for _, r := range a.runs() {
				if r.lcn < 0 || (r.start+r.count)*v.cluster > int64(len(whole)) {
					return
				}
				if _, err := v.r.ReadAt(whole[r.start*v.cluster:(r.start+r.count)*v.cluster], r.lcn*v.cluster); err != nil {
					return
				}
			}
			list = whole[:n]
		}
	})
	// If it is in very many pieces, further records tell where the rest is.
	seen := map[uint64]bool{0: true}
	for len(list) >= 26 {
		n := int(u16(list[4:]))
		if n < 26 || n > len(list) {
			break
		}
		rec := u64(list[16:]) & (1<<48 - 1)
		if u32(list) == 0x80 && list[6] == 0 && !seen[rec] {
			seen[rec] = true
			slices.SortFunc(v.runs, func(a, b run) int { return cmp.Compare(a.start, b.start) })
			x := make([]byte, size)
			at, ok := v.locate(int64(rec) * v.record)
			if !ok {
				return nil, errBad
			}
			at -= at % v.sector
			skip := (int64(rec) * v.record) % v.sector
			if _, err := r.ReadAt(x, at); err != nil {
				return nil, fmt.Errorf("reading the drive: %w", err)
			}
			x = x[skip:]
			if int64(len(x)) < v.record || !fixup(x[:v.record]) || u64(x[32:])&(1<<48-1) != 0 {
				return nil, errBad
			}
			eachAttr(x[:v.record], func(a attr) {
				if a.kind == 0x80 && a.unnamed() && a.nonres {
					v.runs = append(v.runs, a.runs()...)
				}
			})
		}
		list = list[n:]
	}
	slices.SortFunc(v.runs, func(a, b run) int { return cmp.Compare(a.start, b.start) })
	next := int64(0)
	for _, r := range v.runs {
		if r.start != next || r.lcn < 0 || r.count <= 0 {
			return nil, errBad
		}
		next = r.start + r.count
	}
	if v.size <= 0 || v.size > next*v.cluster || v.size/v.record > maxRecords {
		return nil, errBad
	}
	return v, nil
}

// locate says where on the drive a byte of the table is.
func (v *volume) locate(off int64) (int64, bool) {
	for _, r := range v.runs {
		if in := off - r.start*v.cluster; in >= 0 && in < r.count*v.cluster && r.lcn >= 0 {
			return r.lcn*v.cluster + in, true
		}
	}
	return 0, false
}

// fixup checks that all sectors of a record were written together, and puts the
// bytes back that the check marks took the place of.
func fixup(b []byte) bool {
	if len(b) < 48 || string(b[:4]) != "FILE" {
		return false
	}
	off, n := int(u16(b[4:])), int(u16(b[6:]))
	if n != len(b)/512+1 || off < 40 || off+2*n > 510 {
		return false
	}
	for i := 1; i < n; i++ {
		end := b[i*512-2 : i*512]
		if end[0] != b[off] || end[1] != b[off+1] {
			return false
		}
		copy(end, b[off+2*i:off+2*i+2])
	}
	return true
}

type attr struct {
	b      []byte
	kind   uint32
	nonres bool
}

func (a attr) unnamed() bool   { return a.b[9] == 0 }
func (a attr) first() int64    { return int64(u64(a.b[16:])) }
func (a attr) realSize() int64 { return int64(u64(a.b[48:])) }

func (a attr) value() []byte {
	n, off := uint64(u32(a.b[16:])), uint64(u16(a.b[20:]))
	if a.nonres || off+n > uint64(len(a.b)) {
		return nil
	}
	return a.b[off : off+n]
}

func (a attr) runs() (out []run) {
	off := int(u16(a.b[32:]))
	if off < 64 || off >= len(a.b) {
		return nil
	}
	at, lcn := a.first(), int64(0)
	if at < 0 || at > 1<<44 {
		return nil
	}
	for b := a.b[off:]; len(b) > 0 && b[0] != 0; {
		n, m := int(b[0]&15), int(b[0]>>4)
		if n == 0 || n > 8 || m > 8 || 1+n+m > len(b) {
			return nil
		}
		number := func(b []byte) (v int64) { // little endian with sign
			for i := len(b) - 1; i >= 0; i-- {
				v = v<<8 | int64(b[i])
			}
			shift := 64 - 8*len(b)
			return v << shift >> shift
		}
		count := number(b[1 : 1+n])
		if count <= 0 || count > 1<<44 || at > 1<<44 {
			return nil
		}
		r := run{at, count, -1}
		if m > 0 {
			lcn += number(b[1+n : 1+n+m])
			if lcn < 0 || lcn > 1<<44 {
				return nil
			}
			r.lcn = lcn
		}
		out = append(out, r)
		at, b = at+count, b[1+n+m:]
	}
	return out
}

func eachAttr(b []byte, fn func(attr)) {
	for off := int(u16(b[20:])); off >= 40 && off+24 <= len(b); {
		kind, n := u32(b[off:]), int(u32(b[off+4:]))
		if kind == 0xFFFFFFFF || n < 24 || n > len(b)-off {
			return
		}
		a := attr{b[off : off+n], kind, b[off+8] != 0}
		if !a.nonres || n >= 64 {
			fn(a)
		}
		off += n
	}
}

// extra is what a record says about another one, for files with many attributes.
type extra struct {
	rec  uint32
	seq  uint16
	size int64
	tag  uint32
	what byte // 's' size, 't' tag, 'l' link
	l    link
}

// batch is what one worker found.
type batch struct {
	links   []link
	names   []byte
	extras  []extra
	skipped int64
}

func (x *Index) parse(rec uint32, b []byte, out *batch) {
	if string(b[:4]) != "FILE" { // never used
		if string(b[:4]) == "BAAD" {
			out.skipped++
		}
		return
	}
	if u16(b[22:])&1 == 0 { // deleted
		return
	}
	if !fixup(b) {
		out.skipped++
		return
	}
	base, baseSeq := u64(b[32:])&(1<<48-1), u16(b[38:])
	own := base == 0
	if base >= uint64(len(x.files)) {
		out.skipped++
		return
	}
	var f file
	f.used, f.seq = true, u16(b[16:])
	target, seq := rec, f.seq
	if !own {
		target, seq = uint32(base), baseSeq
	}
	eachAttr(b, func(a attr) {
		switch v := a.value(); a.kind {
		case 0x10:
			if len(v) >= 36 {
				f.created, f.modified, f.changed = int64(u64(v)), int64(u64(v[8:])), int64(u64(v[16:]))
				f.attrs = u32(v[32:]) &^ (attrDirectory | attrExtended | attrView)
				if len(v) >= 56 {
					f.sec = u32(v[52:])
				}
			}
		case 0x30:
			if len(v) < 66 || v[65] == 2 { // a second, short name for DOS
				return
			}
			n := int(v[64])
			if len(v) < 66+2*n {
				return
			}
			u := make([]uint16, n)
			for i := range u {
				u[i] = u16(v[66+2*i:])
			}
			parent := u64(v) & (1<<48 - 1)
			if parent >= uint64(len(x.files)) {
				return
			}
			name := string(utf16.Decode(u))
			l := link{uint32(parent), target, uint32(len(out.names)), uint16(len(name)), u16(v[6:])}
			out.names = append(out.names, name...)
			if own {
				out.links = append(out.links, l)
			} else {
				out.extras = append(out.extras, extra{rec: target, seq: seq, what: 'l', l: l})
			}
		case 0x80:
			if !a.unnamed() || a.nonres && a.first() != 0 {
				return
			}
			size := int64(len(v))
			if a.nonres {
				size = max(a.realSize(), 0)
			}
			f.size = size
			if !own {
				out.extras = append(out.extras, extra{rec: target, seq: seq, what: 's', size: size})
			}
		case 0xC0:
			if len(v) >= 4 {
				f.tag = u32(v)
				if !own {
					out.extras = append(out.extras, extra{rec: target, seq: seq, what: 't', tag: f.tag})
				}
			}
		}
	})
	if own {
		if u16(b[22:])&2 != 0 {
			f.attrs |= attrDirectory
			f.size = 0
		}
		x.files[rec] = f
	}
}

func (v *volume) index(ctx context.Context) (*Index, error) {
	x := &Index{files: make([]file, v.size/v.record)}
	type job struct {
		b     []byte
		first uint32
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan job, 4)
	workers := min(max(runtime.NumCPU(), 2), 16)
	pool := sync.Pool{New: func() any { return make([]byte, piece) }}
	batches := make([]batch, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			for j := range jobs {
				for n := range int64(len(j.b)) / v.record {
					x.parse(j.first+uint32(n), j.b[n*v.record:(n+1)*v.record], &batches[i])
				}
				pool.Put(j.b[:piece])
			}
		})
	}
	// A few pieces are read at a time, which keeps an SSD busy. They are next to
	// each other, so a hard disk need not jump much.
	var at atomic.Int64
	total := int64(len(x.files)) * v.record
	var reading sync.WaitGroup
	for range readers {
		reading.Go(func() {
			for ctx.Err() == nil {
				off := at.Add(piece) - piece
				if off >= total {
					return
				}
				b := pool.Get().([]byte)[:min(piece, total-off)]
				if err := v.readTable(b[:cap(b)], off, int64(len(b))); err != nil {
					cancel(err)
					return
				}
				select {
				case jobs <- job{b, uint32(off / v.record)}:
				case <-ctx.Done():
				}
			}
		})
	}
	reading.Wait()
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return x, x.join(batches)
}

// readTable reads whole sectors, as a drive demands. b has room for that.
func (v *volume) readTable(b []byte, off, n int64) error {
	n = (n + v.sector - 1) / v.sector * v.sector
	for done := int64(0); done < n; {
		var part int64
		for _, r := range v.runs {
			if in := off + done - r.start*v.cluster; in >= 0 && in < r.count*v.cluster {
				part = min(n-done, r.count*v.cluster-in)
				if _, err := v.r.ReadAt(b[done:done+part], r.lcn*v.cluster+in); err != nil {
					return fmt.Errorf("reading the drive: %w", err)
				}
				break
			}
		}
		if part == 0 {
			return errBad
		}
		done += part
	}
	return nil
}

// join puts together what the workers found, and orders it by folder.
func (x *Index) join(batches []batch) error {
	var links, names int
	for i := range batches {
		b := &batches[i]
		x.Skipped += b.skipped
		for _, e := range b.extras {
			f := &x.files[e.rec]
			if !f.used || f.seq != e.seq {
				continue
			}
			switch e.what {
			case 'l':
				b.links = append(b.links, e.l)
			case 's':
				if f.attrs&attrDirectory == 0 {
					f.size = e.size
				}
			case 't':
				f.tag = e.tag
			}
		}
		b.extras = nil
		b.links = slices.DeleteFunc(b.links, func(l link) bool {
			p := &x.files[l.parent]
			return !p.used || p.seq != l.seq || p.attrs&attrDirectory == 0 || l.rec < firstNormal || !x.files[l.rec].used
		})
		links, names = links+len(b.links), names+len(b.names)
	}
	if uint64(names) > 1<<32-1 {
		return errors.New("the drive has too many files")
	}
	all := make([]link, 0, links)
	x.names = make([]byte, 0, names)
	for i := range batches {
		base := uint32(len(x.names))
		x.names = append(x.names, batches[i].names...)
		for _, l := range batches[i].links {
			l.name += base
			all = append(all, l)
		}
		batches[i] = batch{}
	}
	x.order(all)
	return nil
}

func (x *Index) order(all []link) {
	// A folder has one place only. If a damaged drive says otherwise, folders could
	// contain each other, and whoever walks through them would never finish.
	placed := make([]bool, len(x.files))
	all = slices.DeleteFunc(all, func(l link) bool {
		if l.rec < firstNormal || x.files[l.rec].attrs&attrDirectory == 0 {
			return l.rec < firstNormal
		}
		again := placed[l.rec]
		placed[l.rec] = true
		return again
	})
	x.first = make([]uint32, len(x.files)+1)
	for _, l := range all {
		x.first[l.parent+1]++
	}
	for i := range x.files {
		x.first[i+1] += x.first[i]
	}
	next := slices.Clone(x.first)
	x.links = make([]link, len(all))
	for _, l := range all {
		x.links[next[l.parent]] = l
		next[l.parent]++
	}
}

func (x *Index) name(l link) string { return string(x.names[l.name : uint32(l.length)+l.name]) }

func (x *Index) in(rec uint32) []link { return x.links[x.first[rec]:x.first[rec+1]] }

// find looks a name up in a folder. An exact match goes before one that differs
// in case, as a folder can be made to tell them apart.
func (x *Index) find(rec uint32, name string) (uint32, bool) {
	var other uint32
	for _, l := range x.in(rec) {
		if n := x.names[l.name : uint32(l.length)+l.name]; string(n) == name {
			return l.rec, true
		} else if other == 0 && len(n) <= 3*len(name) && strings.EqualFold(string(n), name) {
			other = l.rec
		}
	}
	return other, other != 0
}

// Reader looks folders up by path. It remembers where they are.
type Reader struct {
	x     *Index
	known sync.Map // path from the root of the drive -> record
}

func (x *Index) Reader() *Reader { return &Reader{x: x} }

// folder finds a folder by its path from the root of the drive. It does not
// follow links to other places.
func (r *Reader) folder(path string) (uint32, bool) {
	path = strings.Trim(path, `\`)
	if path == "" {
		return rootRecord, len(r.x.files) > rootRecord
	}
	if rec, ok := r.known.Load(path); ok {
		return rec.(uint32), true
	}
	i := strings.LastIndexByte(path, '\\')
	up, ok := r.folder(path[:max(i, 0)])
	if !ok {
		return 0, false
	}
	rec, ok := r.x.find(up, path[i+1:])
	if !ok || r.x.files[rec].attrs&attrDirectory == 0 || r.x.files[rec].tag != 0 {
		return 0, false
	}
	r.known.Store(path, rec)
	return rec, true
}

// List returns what is in a folder, or false if the index does not know it.
func (r *Reader) List(path string) ([]Entry, bool) {
	rec, ok := r.folder(path)
	if !ok {
		return nil, false
	}
	path = strings.Trim(path, `\`)
	if path != "" {
		path += `\`
	}
	list := r.x.in(rec)
	out := make([]Entry, len(list))
	for i, l := range list {
		f, name := &r.x.files[l.rec], r.x.name(l)
		out[i] = Entry{name, f.attrs, f.tag, f.size, f.modified, f.changed, f.created, uint64(f.seq)<<48 | uint64(l.rec)}
		if f.attrs&attrDirectory != 0 && f.tag == 0 {
			r.known.Store(path+name, l.rec)
		}
	}
	return out, true
}

// Permissions returns a number that all files with the same permissions share,
// or 0 if that is not known.
func (r *Reader) Permissions(path string) uint32 {
	if rec, ok := r.folder(path); ok {
		return r.x.files[rec].sec
	}
	return 0
}
