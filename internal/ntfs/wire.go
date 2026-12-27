package ntfs

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
)

const (
	wireMagic = "stowaway file index 1\n"
	wireFile  = 8*4 + 4*3 + 2 + 1
	wireLink  = 4*3 + 2*2
)

// write sends an index to another process.
func (x *Index) write(w io.Writer) error {
	b := bufio.NewWriterSize(w, 1<<20)
	b.WriteString(wireMagic)
	le := binary.LittleEndian
	head := le.AppendUint64(nil, uint64(len(x.files)))
	head = le.AppendUint64(head, uint64(len(x.links)))
	head = le.AppendUint64(head, uint64(len(x.names)))
	head = le.AppendUint64(head, uint64(x.Skipped))
	b.Write(head)
	buf := make([]byte, 0, 64)
	for i := range x.files {
		f := &x.files[i]
		buf = buf[:0]
		for _, v := range [...]int64{f.size, f.modified, f.changed, f.created} {
			buf = le.AppendUint64(buf, uint64(v))
		}
		buf = le.AppendUint32(le.AppendUint32(le.AppendUint32(buf, f.attrs), f.tag), f.sec)
		buf = le.AppendUint16(buf, f.seq)
		used := byte(0)
		if f.used {
			used = 1
		}
		b.Write(append(buf, used))
	}
	for _, l := range x.links {
		buf = le.AppendUint32(le.AppendUint32(le.AppendUint32(buf[:0], l.parent), l.rec), l.name)
		b.Write(le.AppendUint16(le.AppendUint16(buf, l.length), l.seq))
	}
	b.Write(x.names)
	return b.Flush()
}

var errWire = errors.New("the helper sent something that is not a file index")

// readIndex is the other end of write. It believes nothing.
func readIndex(b *bufio.Reader) (*Index, error) {
	head := make([]byte, len(wireMagic)+32)
	if _, err := io.ReadFull(b, head); err != nil {
		return nil, err
	}
	n := head[len(wireMagic):]
	files, links, names := u64(n), u64(n[8:]), u64(n[16:])
	if string(head[:len(wireMagic)]) != wireMagic || files <= rootRecord || files > maxRecords || links > maxRecords || names > 1<<32-1 {
		return nil, errWire
	}
	x := &Index{files: make([]file, files), Skipped: int64(u64(n[24:]))}
	buf := make([]byte, wireFile)
	for i := range x.files {
		if _, err := io.ReadFull(b, buf); err != nil {
			return nil, err
		}
		x.files[i] = file{int64(u64(buf)), int64(u64(buf[8:])), int64(u64(buf[16:])), int64(u64(buf[24:])),
			u32(buf[32:]), u32(buf[36:]), u32(buf[40:]), u16(buf[44:]), buf[46] == 1}
	}
	all := make([]link, links)
	buf = buf[:wireLink]
	for i := range all {
		if _, err := io.ReadFull(b, buf); err != nil {
			return nil, err
		}
		l := link{u32(buf), u32(buf[4:]), u32(buf[8:]), u16(buf[12:]), u16(buf[14:])}
		if uint64(l.parent) >= files || uint64(l.rec) >= files || uint64(l.name)+uint64(l.length) > names {
			return nil, errWire
		}
		all[i] = l
	}
	x.names = make([]byte, names)
	if _, err := io.ReadFull(b, x.names); err != nil {
		return nil, err
	}
	x.order(all)
	return x, nil
}
