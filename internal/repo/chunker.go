package repo

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// Chunk sizes. They are part of the repository config, so they can change for
// new repositories without breaking old ones.
const (
	defaultMinChunk = 512 << 10
	defaultAvgChunk = 2 << 20
	defaultMaxChunk = 8 << 20
)

type chunkParams struct {
	Min int `json:"min"`
	Avg int `json:"avg"` // a power of two
	Max int `json:"max"`
}

func (p chunkParams) valid() bool {
	return p.Min >= 1<<10 && p.Min < p.Avg && p.Avg < p.Max && p.Max <= 64<<20 && p.Avg&(p.Avg-1) == 0
}

// chunkTable is a content-defined chunker (FastCDC with normalised chunking).
// Cut points depend only on nearby content, so inserting a byte into a file
// changes one or two chunks instead of all that follow. The gear table is
// derived from a secret, so chunk sizes do not identify known files.
type chunkTable struct {
	chunkParams
	gear         [256]uint64
	maskS, maskL uint64
}

func newChunkTable(p chunkParams, seed [32]byte) *chunkTable {
	t := &chunkTable{chunkParams: p}
	var block [40]byte
	copy(block[:], seed[:])
	for i := range t.gear {
		binary.BigEndian.PutUint64(block[32:], uint64(i))
		sum := sha256.Sum256(block[:])
		t.gear[i] = binary.BigEndian.Uint64(sum[:])
	}
	bits := 0
	for 1<<bits < p.Avg {
		bits++
	}
	// The top bits of a gear hash depend on the most bytes of context.
	mask := func(n int) uint64 { return ^uint64(0) << (64 - n) }
	t.maskS, t.maskL = mask(bits+2), mask(bits-2) // harder to cut before Avg, easier after
	return t
}

// cut returns the length of the first chunk of b. b must hold Max bytes unless
// the input ends earlier.
func (t *chunkTable) cut(b []byte) int {
	if len(b) <= t.Min {
		return len(b)
	}
	n := min(len(b), t.Max)
	mid := min(n, t.Avg)
	var h uint64
	i := t.Min
	for ; i < mid; i++ {
		h = h<<1 + t.gear[b[i]]
		if h&t.maskS == 0 {
			return i + 1
		}
	}
	for ; i < n; i++ {
		h = h<<1 + t.gear[b[i]]
		if h&t.maskL == 0 {
			return i + 1
		}
	}
	return n
}

type chunker struct {
	t    *chunkTable
	r    io.Reader
	buf  []byte
	n    int // valid bytes in buf
	done bool
}

func (t *chunkTable) reader(r io.Reader) *chunker { return &chunker{t: t, r: r} }

// next returns the next chunk in a fresh slice, or io.EOF.
func (c *chunker) next() ([]byte, error) {
	for !c.done && c.n < c.t.Max {
		if c.n == len(c.buf) { // grow gradually: most files are small
			c.buf = append(c.buf, make([]byte, min(max(64<<10, len(c.buf)*3), c.t.Max-len(c.buf)))...)
		}
		n, err := c.r.Read(c.buf[c.n:])
		c.n += n
		if errors.Is(err, io.EOF) {
			c.done = true
		} else if err != nil {
			return nil, err
		}
	}
	if c.n == 0 {
		return nil, io.EOF
	}
	n := c.t.cut(c.buf[:c.n])
	out := make([]byte, n)
	copy(out, c.buf)
	c.n = copy(c.buf, c.buf[n:c.n])
	return out, nil
}
