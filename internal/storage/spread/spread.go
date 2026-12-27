// Package spread stores one backup across several storage providers so that
// losing any Parity of them loses nothing. It is a storage.Backend composed
// from other backends in code.
//
// # Placement
//
// Objects under data/ and index/ are Reed-Solomon coded into Data+Parity
// shards, one per member. Every other object (config, keys/, snapshots/,
// locks/, trash/) is copied in full to every member, so that any single
// surviving provider still has the key slots.
//
// # Member object layout
//
//	offset  size  field
//	0       4     magic "STWS"
//	4       1     format version (1)
//	5       1     data shards
//	6       1     parity shards
//	7       1     shard index
//	8       8     original object size, big endian
//	16      4     block size (65536)
//	20      8     write stamp (unix ns; non-zero only for config and locks/)
//	28      16    SHA-256(bytes 0..27), truncated
//	44            blocks: up to 64 KiB of payload followed by
//	              SHA-256(index, block number, payload), truncated to 16 bytes
//	end           trailer of zeros (coded objects with Data > 1 only)
//
// A full copy is stored as data=1, parity=0, index=0, so that the copies on all
// members are identical. The shard index is always taken from the stored bytes
// (header and block checksums), never from the member's position, so members
// can be listed in any order. Data and Parity cannot change for existing
// objects.
//
// Data shard i holds bytes [i*S, (i+1)*S) of the object, zero padded, so a
// healthy ranged read touches only the members that hold the range.
//
// # Recovering sizes from a listing
//
// A listing reports only member object sizes, and one shard of length about
// size/Data cannot identify the size. So for Data > 1 we use S = size/Data+1,
// let d = Data*S-size (1..Data), and append d*w[i] zero bytes to shard i. The
// weights w are fixed, chosen so that every d*(w[i]-w[j]) is distinct: the
// lengths of any two different shards of an object therefore give i, j, d, S
// and the size exactly, with no extra request. Only when a single shard of an
// object is visible (other members down or damaged) does List read its header.
// With Data == 1 there is no padding or trailer and any copy gives the size.
//
// # Reads
//
// A ranged read needs the object size to find its shard. The size is kept in a
// bounded cache filled by Put, List and earlier reads; on a miss one 44 byte
// header read from one member fills it. Guessing the size is not possible and
// encoding it in the key would break Get, so that is the one extra request,
// paid once per object. Blocks are verified against their checksums; a bad or
// missing block is an erasure and is rebuilt from other members. A member that
// has not answered within HedgeDelay is bypassed in the same way.
//
// # Overwritten objects
//
// config and locks/ are the only objects rewritten with new content. Reads of
// them ask every member and return the valid copy with the newest write stamp,
// so a member that missed an update does not win. They wait for so many members
// that one of them must have the newest copy, even if an older one is there
// sooner. Only if every member holding the newest copy fails or times out, an
// older valid copy is returned.
//
// # Availability
//
// Put needs MinWrite members, so by default it goes on with members down; what
// it writes then has less redundancy until Heal runs. List, and so restoring,
// works with up to min(MinWrite-1, Parity) members unavailable, which by
// default is Parity. A member that answers but has no config while another
// member has one was replaced or not fully healed: it counts as unavailable,
// and its "not found" is not believed. Heal therefore restores the config
// last. Every request to a member is bounded by MemberTimeout plus time for
// its size, whether or not the member honours cancellation.
//
// # Limits
//
// Delete needs every member to confirm. If it fails part way and Heal runs
// before the retry, Heal may restore the object; the retry removes it again.
package spread

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/reedsolomon"

	"stowaway/internal/storage"
)

const (
	magic      = "STWS"
	version    = 1
	headerSize = 44
	blockSize  = 64 << 10
	sumSize    = 16
	stride     = blockSize + sumSize

	maxMembers = 32
	cacheLimit = 1 << 14
)

// Options configures a spread backend.
type Options struct {
	Data, Parity int // Data >= 1, Parity >= 0; Data == 1 is plain mirroring

	Names []string // what error messages call the members

	// MinWrite is how many members must store an object for Put to succeed,
	// at least Data. The default is max(Data, Parity+1), capped at
	// Data+Parity: the smallest number for which a listing with Parity members
	// unavailable still meets every accepted write. With no parity all members
	// are required. An object written with members missing has less
	// redundancy until Heal runs; OnDegraded reports each with op "put".
	MinWrite int

	// OnDegraded is told of a member that failed although the operation
	// succeeded. It may be called concurrently.
	OnDegraded func(backend int, op, key string, err error)

	// ReadPreference orders members, cheapest first, wherever a read has a
	// choice. Members left out follow in their configured order.
	ReadPreference []int

	// MemberTimeout bounds how long a member may take to answer, or to make
	// progress in a listing, before it is treated as unavailable. Transfers get
	// extra time for their size. The default is one minute.
	MemberTimeout time.Duration

	// HedgeDelay is how long a read waits for a member before also asking
	// others. The default is 5 seconds.
	HedgeDelay time.Duration
}

// Spread is the backend returned by New.
type Spread struct {
	members []storage.Backend
	o       Options
	n       int
	order   []int
	minRate int64               // the constant, except in tests
	rs      reedsolomon.Encoder // nil unless Data > 1 and Parity > 0
	weights []int64             // trailer weights, nil when Data == 1
	diffs   map[int64]diff

	mu     sync.Mutex
	sizes  map[string]int64 // write-once objects only
	healed []bool           // members known to hold the config
	hints  []int            // shard index last seen on each member
	stamp  int64            // the last write stamp given out
}

// nextStamp is the time, but always later than the stamp before: clocks tick
// coarsely (0.5 ms on Windows) and are sometimes set back.
func (s *Spread) nextStamp() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stamp = max(time.Now().UnixNano(), s.stamp+1)
	return s.stamp
}

// diff explains the length difference between two shards of one object.
type diff struct {
	long int   // index of the longer shard
	d    int64 // padding
}

var _ storage.Backend = (*Spread)(nil)

// New combines backends. len(backends) must be Data+Parity.
func New(backends []storage.Backend, o Options) (storage.Backend, error) {
	n := o.Data + o.Parity
	if o.Data < 1 || o.Parity < 0 || n > maxMembers {
		return nil, fmt.Errorf("spread: invalid layout %d+%d", o.Data, o.Parity)
	}
	if len(backends) != n {
		return nil, fmt.Errorf("spread: layout %d+%d needs %d backends, got %d", o.Data, o.Parity, n, len(backends))
	}
	switch {
	case o.Parity == 0:
		o.MinWrite = n
	case o.MinWrite == 0:
		o.MinWrite = min(max(o.Data, o.Parity+1), n)
	case o.MinWrite < o.Data || o.MinWrite > n:
		return nil, fmt.Errorf("spread: MinWrite %d must be between %d and %d", o.MinWrite, o.Data, n)
	}
	if o.HedgeDelay <= 0 {
		o.HedgeDelay = 5 * time.Second
	}
	if o.MemberTimeout <= 0 {
		o.MemberTimeout = time.Minute
	}
	s := &Spread{
		members: append([]storage.Backend(nil), backends...),
		o:       o,
		n:       n,
		minRate: minRate,
		sizes:   map[string]int64{},
		hints:   make([]int, n),
		healed:  make([]bool, n),
	}
	used := make([]bool, n)
	for _, m := range o.ReadPreference {
		if m < 0 || m >= n || used[m] {
			return nil, fmt.Errorf("spread: invalid ReadPreference %v", o.ReadPreference)
		}
		used[m] = true
		s.order = append(s.order, m)
	}
	for m := range n {
		s.hints[m] = m
		if !used[m] {
			s.order = append(s.order, m)
		}
	}
	if o.Data > 1 {
		if o.Parity > 0 {
			rs, err := reedsolomon.New(o.Data, o.Parity)
			if err != nil {
				return nil, fmt.Errorf("spread: %w", err)
			}
			s.rs = rs
		}
		s.weights, s.diffs = trailerWeights(o.Data, n)
	}
	return s, nil
}

// trailerWeights greedily picks increasing weights such that d*(w[i]-w[j]) is
// unique over all pairs i > j and d in 1..data. It is part of the format.
func trailerWeights(data, n int) ([]int64, map[int64]diff) {
	w := []int64{0}
	diffs := map[int64]diff{}
	for next := int64(1); len(w) < n; next++ {
		add := map[int64]diff{}
		ok := true
	check:
		for _, prev := range w {
			for d := int64(1); d <= int64(data); d++ {
				v := d * (next - prev)
				_, a := diffs[v]
				_, b := add[v]
				if a || b {
					ok = false
					break check
				}
				add[v] = diff{long: len(w), d: d}
			}
		}
		if ok {
			for k, v := range add {
				diffs[k] = v
			}
			w = append(w, next)
		}
	}
	return w, diffs
}

func coded(key string) bool {
	return strings.HasPrefix(key, "data/") || strings.HasPrefix(key, "index/")
}

// mutable reports whether key may be rewritten with different content.
func mutable(key string) bool {
	return key == "config" || strings.HasPrefix(key, "locks/")
}

// layout is how one kind of object is stored.
type layout struct{ data, parity int }

func (s *Spread) layout(key string) layout {
	if coded(key) {
		return layout{s.o.Data, s.o.Parity}
	}
	return layout{1, 0}
}

// shardLen is the payload length S of every shard.
func (l layout) shardLen(size int64) int64 {
	if l.data == 1 {
		return size
	}
	return size/int64(l.data) + 1
}

// readData is how many members must answer to rebuild a block.
func (l layout) readData() int { return l.data }

func blockCount(shardLen int64) int64 { return (shardLen + blockSize - 1) / blockSize }

// bodyLen is the length of the payload and its checksums.
func bodyLen(shardLen int64) int64 { return shardLen + sumSize*blockCount(shardLen) }

func shardLenOfBody(body int64) (int64, bool) {
	if body < 0 {
		return 0, false
	}
	q, r := body/stride, body%stride
	switch {
	case r == 0:
		return q * blockSize, true
	case r <= sumSize:
		return 0, false
	}
	return q*blockSize + r - sumSize, true
}

type header struct {
	data, parity, index int
	size, stamp         int64
}

func putHeader(b []byte, h header) {
	copy(b, magic)
	b[4], b[5], b[6], b[7] = version, byte(h.data), byte(h.parity), byte(h.index)
	binary.BigEndian.PutUint64(b[8:], uint64(h.size))
	binary.BigEndian.PutUint32(b[16:], blockSize)
	binary.BigEndian.PutUint64(b[20:], uint64(h.stamp))
	sum := sha256.Sum256(b[:28])
	copy(b[28:headerSize], sum[:])
}

// ErrCorrupt is reported to OnDegraded for a member holding damaged data.
var ErrCorrupt = errors.New("corrupt shard")

// parseHeader validates a header against the layout expected for its key.
func parseHeader(b []byte, l layout) (header, error) {
	var h header
	if len(b) < headerSize || string(b[:4]) != magic {
		return h, fmt.Errorf("%w: bad header", ErrCorrupt)
	}
	sum := sha256.Sum256(b[:28])
	if string(sum[:sumSize]) != string(b[28:headerSize]) {
		return h, fmt.Errorf("%w: bad header checksum", ErrCorrupt)
	}
	h = header{
		data: int(b[5]), parity: int(b[6]), index: int(b[7]),
		size:  int64(binary.BigEndian.Uint64(b[8:])),
		stamp: int64(binary.BigEndian.Uint64(b[20:])),
	}
	if b[4] != version || binary.BigEndian.Uint32(b[16:]) != blockSize {
		return h, fmt.Errorf("unsupported shard format %d", b[4])
	}
	if h.data != l.data || h.parity != l.parity {
		return h, fmt.Errorf("stored as %d+%d, configured as %d+%d", h.data, h.parity, l.data, l.parity)
	}
	if h.index >= l.data+l.parity || h.size < 0 {
		return h, fmt.Errorf("%w: bad header fields", ErrCorrupt)
	}
	return h, nil
}

func blockSum(index int, block int64, data []byte) [sumSize]byte {
	d := sha256.New()
	var p [9]byte
	p[0] = byte(index)
	binary.BigEndian.PutUint64(p[1:], uint64(block))
	d.Write(p[:])
	d.Write(data)
	var out [sha256.Size]byte
	d.Sum(out[:0])
	return [sumSize]byte(out[:sumSize])
}

// encode builds the member objects for data: one per shard index.
func (s *Spread) encode(l layout, data []byte, stamp int64) ([][]byte, error) {
	size := int64(len(data))
	S := l.shardLen(size)
	out := make([][]byte, l.data+l.parity)
	for i := range out {
		var trail int64
		if l.data > 1 {
			trail = (int64(l.data)*S - size) * s.weights[i]
		}
		out[i] = make([]byte, headerSize+bodyLen(S)+trail)
		putHeader(out[i], header{l.data, l.parity, i, size, stamp})
	}
	views := make([][]byte, len(out))
	for b := range blockCount(S) {
		start := headerSize + b*stride
		n := min(blockSize, S-b*blockSize)
		for i := range out {
			views[i] = out[i][start : start+n]
			switch {
			case i < l.data:
				from := min(int64(i)*S+b*blockSize, size)
				copy(views[i], data[from:min(from+n, size)])
			case l.data == 1:
				copy(views[i], views[0])
			}
		}
		if l.data > 1 && l.parity > 0 {
			if err := s.rs.Encode(views); err != nil {
				return nil, fmt.Errorf("spread: encode: %w", err)
			}
		}
		for i := range out {
			sum := blockSum(i, b, views[i])
			copy(out[i][start+n:], sum[:])
		}
	}
	return out, nil
}

// each runs fn once per member, in parallel, and returns the errors by member.
func (s *Spread) each(fn func(m int, b storage.Backend) error) []error {
	errs := make([]error, s.n)
	var wg sync.WaitGroup
	for m, b := range s.members {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[m] = fn(m, b)
		}()
	}
	wg.Wait()
	return errs
}

// failure summarises member errors. Member errors are formatted, not wrapped,
// so that one member's ErrNotExist or ErrPermanent does not classify the whole.
func (s *Spread) failure(op, key string, errs []error, permanent bool) error {
	var parts []string
	for m, err := range errs {
		if err != nil {
			parts = append(parts, s.name(m)+": "+err.Error())
		}
	}
	what := map[string]string{"put": "too few destinations could store", "get": "too few destinations could read",
		"list": "too few destinations could list", "delete": "not every destination could delete"}[op]
	if what == "" {
		what = "no destination could be reached"
	}
	err := fmt.Errorf("%s (%s)", strings.TrimSpace(what+" "+key), strings.Join(parts, "; "))
	if permanent {
		return storage.Permanent(err)
	}
	return err
}

func (s *Spread) name(m int) string {
	if m < len(s.o.Names) {
		return strconv.Quote(s.o.Names[m])
	}
	return fmt.Sprintf("member %d", m)
}

func (s *Spread) degraded(m int, op, key string, err error) {
	if s.o.OnDegraded != nil {
		s.o.OnDegraded(m, op, key, err)
	}
}

func (s *Spread) cachedSize(key string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sizes[key]
	return v, ok
}

func (s *Spread) remember(key string, size int64) {
	if mutable(key) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sizes[key]; !ok && len(s.sizes) >= cacheLimit {
		for k := range s.sizes { // evict an arbitrary entry
			delete(s.sizes, k)
			break
		}
	}
	s.sizes[key] = size
}

func (s *Spread) forget(key string) {
	s.mu.Lock()
	delete(s.sizes, key)
	s.mu.Unlock()
}

func (s *Spread) hint(m int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hints[m]
}

func (s *Spread) setHint(m, index int) {
	s.mu.Lock()
	s.hints[m] = index
	s.mu.Unlock()
}

// Put writes all shards in parallel and succeeds if MinWrite members stored
// theirs.
func (s *Spread) Put(ctx context.Context, key string, data []byte) error {
	if !storage.ValidKey(key) {
		return storage.Permanent(fmt.Errorf("invalid key %q", key))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var stamp int64
	if mutable(key) {
		stamp = s.nextStamp()
	}
	l := s.layout(key)
	shards, err := s.encode(l, data, stamp)
	if err != nil {
		return err
	}
	s.forget(key)
	errs := s.putAll(ctx, key, shards)
	stored, permanent := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			stored++
		case errors.Is(err, storage.ErrPermanent):
			permanent++
		}
	}
	if stored < s.o.MinWrite {
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.failure("put", key, errs, s.n-permanent < s.o.MinWrite)
	}
	for m, err := range errs {
		if err != nil {
			s.degraded(m, "put", key, err)
		} else if coded(key) {
			s.setHint(m, m)
		}
	}
	s.remember(key, int64(len(data)))
	return nil
}

// putAll writes every member's object. Once MinWrite have succeeded, the rest
// get as long again (at least MemberTimeout) and are then cancelled.
func (s *Spread) putAll(ctx context.Context, key string, shards [][]byte) []error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		m   int
		err error
	}
	ch := make(chan result, s.n)
	begin := time.Now()
	for m := range s.members {
		go func() { ch <- result{m, s.put(pctx, m, key, shards[m%len(shards)])} }()
	}
	errs := make([]error, s.n)
	var grace <-chan time.Time
	late := false
	for pending, stored := s.n, 0; pending > 0; {
		select {
		case r := <-ch:
			pending--
			errs[r.m] = r.err
			if r.err != nil && late && ctx.Err() == nil {
				errs[r.m] = fmt.Errorf("%w: too far behind the other members", errTimeout)
			}
			if r.err == nil {
				if stored++; stored == s.o.MinWrite && pending > 0 {
					grace = time.After(max(s.o.MemberTimeout, time.Since(begin)))
				}
			}
		case <-grace:
			late = true
			cancel()
		}
	}
	return errs
}

// Delete removes key from every member. It fails unless all of them confirm.
func (s *Spread) Delete(ctx context.Context, key string) error {
	s.forget(key)
	if key == configKey {
		defer s.forgetHealed()
	}
	errs := s.each(func(_ int, b storage.Backend) error {
		_, err := call(ctx, s.o.MemberTimeout, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, b.Delete(ctx, key)
		})
		return err
	})
	failed, permanent := 0, 0
	for _, err := range errs {
		if err != nil {
			failed++
			if errors.Is(err, storage.ErrPermanent) {
				permanent++
			}
		}
	}
	if failed == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.failure("delete", key, errs, failed == permanent)
}

// Location describes all members.
func (s *Spread) Location() string {
	locs := make([]string, s.n)
	for i, b := range s.members {
		locs[i] = b.Location()
	}
	return fmt.Sprintf("spread %d+%d (%s)", s.o.Data, s.o.Parity, strings.Join(locs, ", "))
}

// Close closes every member.
func (s *Spread) Close() error {
	var errs []error
	for _, b := range s.members {
		errs = append(errs, b.Close())
	}
	return errors.Join(errs...)
}
