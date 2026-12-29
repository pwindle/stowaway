package repo

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"stowaway/internal/crypto"
)

// A pack is a sequence of sealed blobs followed by a sealed header:
//
//	blob | blob | ... | sealed header | uint32 header length | "STOWPK01"
//
// It is named after the SHA-256 of all its bytes, so its integrity can be
// checked without any key. The header repeats what the index says, which allows
// the index to be rebuilt from packs alone.
const (
	packMagic      = "STOWPK01"
	packTrailer    = 4 + len(packMagic)
	packEntrySize  = 1 + 32 + 4 + 4
	maxPackHeader  = 64 << 20
	defaultPack    = 32 << 20
	minPackSetting = 1 << 10
	maxPackSetting = 512 << 20
)

// packBlob locates one blob inside a pack.
type packBlob struct {
	id     crypto.ID
	offset uint32
	length uint32 // sealed length
	raw    uint32 // plaintext length
}

// packInfo is what the index knows about a pack.
type packInfo struct {
	id      crypto.ID
	kind    crypto.Kind
	size    uint32
	created int64 // unix seconds
	trashed int64 // unix seconds, 0 while the pack is in use, negative if damaged
	blobs   []packBlob

	loose bool // found at the provider, but no index object lists it
	far   bool // from a map, with only the blob that was asked for
	bare  bool // its trash record lacks the blobs; only an index object knows them
}

func (p *packInfo) live() bool { return p.trashed == 0 && !p.loose }

func packKey(id crypto.ID) string { s := id.String(); return "data/" + s[:2] + "/" + s }

func parsePackKey(key string) (crypto.ID, bool) {
	if len(key) != 5+3+64 || key[:5] != "data/" || key[7] != '/' || key[5:7] != key[8:10] {
		return crypto.ID{}, false
	}
	id, err := crypto.ParseID(key[8:])
	return id, err == nil
}

type packBuilder struct {
	kind  crypto.Kind
	buf   []byte
	blobs []packBlob
}

func (p *packBuilder) add(id crypto.ID, sealed []byte, raw int) {
	p.blobs = append(p.blobs, packBlob{id: id, offset: uint32(len(p.buf)), length: uint32(len(sealed)), raw: uint32(raw)})
	p.buf = append(p.buf, sealed...)
}

// finish appends the header and names the pack.
func (p *packBuilder) finish(k *crypto.Keys, now int64) *packInfo {
	h := make([]byte, 0, len(p.blobs)*packEntrySize)
	for _, b := range p.blobs {
		h = append(h, byte(p.kind))
		h = append(h, b.id[:]...)
		h = binary.BigEndian.AppendUint32(h, b.length)
		h = binary.BigEndian.AppendUint32(h, b.raw)
	}
	sealed := k.SealMeta("pack-header", "", h)
	p.buf = append(p.buf, sealed...)
	p.buf = binary.BigEndian.AppendUint32(p.buf, uint32(len(sealed)))
	p.buf = append(p.buf, packMagic...)
	return &packInfo{id: sha256.Sum256(p.buf), kind: p.kind, size: uint32(len(p.buf)), created: now, blobs: p.blobs}
}

// parsePack reads the header of a complete pack.
func parsePack(k *crypto.Keys, data []byte) (*packInfo, error) {
	p, _, err := parsePackTail(k, data, uint32(len(data)))
	if err == nil && p == nil {
		err = errors.New("pack header length is out of range")
	}
	if err != nil {
		return nil, err
	}
	p.id = sha256.Sum256(data)
	return p, nil
}

// parsePackTail reads the header from the last bytes of a pack of the given
// size. If tail is too short, it returns no pack and how many bytes it needs.
// The caller sets the ID.
func parsePackTail(k *crypto.Keys, tail []byte, size uint32) (*packInfo, int, error) {
	if len(tail) < packTrailer || string(tail[len(tail)-len(packMagic):]) != packMagic {
		return nil, 0, errors.New("not a pack, or truncated")
	}
	body := tail[:len(tail)-packTrailer]
	hl := binary.BigEndian.Uint32(tail[len(body):])
	if hl > maxPackHeader || uint64(hl)+uint64(packTrailer) > uint64(size) {
		return nil, 0, errors.New("pack header length is out of range")
	}
	if int(hl) > len(body) {
		return nil, int(hl) + packTrailer, nil
	}
	h, err := k.OpenMeta("pack-header", "", body[len(body)-int(hl):])
	if err != nil {
		return nil, 0, fmt.Errorf("pack header: %w", err)
	}
	if len(h)%packEntrySize != 0 || len(h) == 0 {
		return nil, 0, errors.New("pack header is malformed")
	}
	p := &packInfo{kind: crypto.Kind(h[0]), size: size}
	off, end := uint64(0), uint64(size)-uint64(packTrailer)-uint64(hl)
	for ; len(h) > 0; h = h[packEntrySize:] {
		b := packBlob{offset: uint32(off), length: binary.BigEndian.Uint32(h[33:]), raw: binary.BigEndian.Uint32(h[37:])}
		copy(b.id[:], h[1:33])
		off += uint64(b.length)
		if crypto.Kind(h[0]) != p.kind || !p.kind.Valid() || off > end {
			return nil, 0, errors.New("pack header is inconsistent")
		}
		p.blobs = append(p.blobs, b)
	}
	if off != end {
		return nil, 0, errors.New("pack header does not cover the pack")
	}
	return p, 0, nil
}

// Index and trash objects hold a list of packs in this encoding:
//
//	magic(4) | version(1) | uint32 packs | pack...
//	pack: id(32) | kind(1) | uint32 size | int64 created | int64 trashed | uint32 blobs | blob...
//	blob: id(32) | uint32 length | uint32 raw
//
// Blob offsets are implied, since blobs are stored back to back.
const packListMagic = "SWPL\x01"

func encodePacks(packs []*packInfo) []byte {
	n := len(packListMagic) + 4
	for _, p := range packs {
		n += 57 + 40*len(p.blobs)
	}
	b := make([]byte, 0, n)
	b = append(b, packListMagic...)
	b = binary.BigEndian.AppendUint32(b, uint32(len(packs)))
	for _, p := range packs {
		b = append(b, p.id[:]...)
		b = append(b, byte(p.kind))
		b = binary.BigEndian.AppendUint32(b, p.size)
		b = binary.BigEndian.AppendUint64(b, uint64(p.created))
		b = binary.BigEndian.AppendUint64(b, uint64(p.trashed))
		b = binary.BigEndian.AppendUint32(b, uint32(len(p.blobs)))
		for _, bl := range p.blobs {
			b = append(b, bl.id[:]...)
			b = binary.BigEndian.AppendUint32(b, bl.length)
			b = binary.BigEndian.AppendUint32(b, bl.raw)
		}
	}
	return b
}

func decodePacks(b []byte) ([]*packInfo, error) {
	bad := errors.New("pack list is malformed")
	if len(b) < len(packListMagic)+4 || string(b[:len(packListMagic)]) != packListMagic {
		return nil, errors.New("pack list has an unknown format; a newer version of Stowaway may have written it")
	}
	b = b[len(packListMagic):]
	n := binary.BigEndian.Uint32(b)
	b = b[4:]
	var packs []*packInfo
	for ; n > 0; n-- {
		if len(b) < 57 {
			return nil, bad
		}
		p := &packInfo{kind: crypto.Kind(b[32]), size: binary.BigEndian.Uint32(b[33:]),
			created: int64(binary.BigEndian.Uint64(b[37:])), trashed: int64(binary.BigEndian.Uint64(b[45:]))}
		copy(p.id[:], b)
		c := int(binary.BigEndian.Uint32(b[53:]))
		b = b[57:]
		if c > len(b)/40 {
			return nil, bad
		}
		p.blobs = make([]packBlob, c)
		off := uint64(0)
		for i := range p.blobs {
			bl := &p.blobs[i]
			copy(bl.id[:], b)
			bl.offset, bl.length, bl.raw = uint32(off), binary.BigEndian.Uint32(b[32:]), binary.BigEndian.Uint32(b[36:])
			off += uint64(bl.length)
			b = b[40:]
		}
		if off > uint64(p.size) {
			return nil, bad
		}
		packs = append(packs, p)
	}
	if len(b) != 0 {
		return nil, bad
	}
	return packs, nil
}
