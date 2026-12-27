package spread

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"stowaway/internal/storage"
)

// response is one member's answer.
type response struct {
	id  int // request number
	m   int
	buf []byte
	err error
}

// tally accumulates why members could not help with a read.
type tally struct {
	errs      []error
	missing   int // members that definitely do not have the object
	transient int // members that might answer if asked again
}

func (t *tally) add(m int, err error) {
	if t.errs[m] != nil {
		return
	}
	t.errs[m] = err
	switch {
	case errors.Is(err, storage.ErrNotExist):
		t.missing++
	case errors.Is(err, storage.ErrPermanent), errors.Is(err, ErrCorrupt):
	default:
		t.transient++
	}
}

// readError classifies a failed read. ErrNotExist is only returned when so many
// members lack the object that it cannot exist, never because of an outage.
func (s *Spread) readError(key string, l layout, t *tally) error {
	if t.missing > s.n-l.readData() {
		return fmt.Errorf("spread: %s: %w", key, storage.ErrNotExist)
	}
	return s.failure("get", key, t.errs, t.transient == 0)
}

func (s *Spread) report(key string, t *tally) {
	for m, err := range t.errs {
		if err != nil {
			s.degraded(m, "get", key, err)
		}
	}
}

// patience is how long a lookup waits for the remaining members once some say
// they do not have the object.
func (s *Spread) patience() time.Duration {
	return max(2*s.o.HedgeDelay, min(s.o.MemberTimeout/4, time.Second))
}

// probe reads headers, one member at a time unless one is slow or lacks the
// object, until it finds a valid one. It returns the header and its member.
func (s *Spread) probe(ctx context.Context, key string) (header, int, error) {
	l := s.layout(key)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan response, s.n)
	next, pending := 0, 0
	launch := func(count int) {
		for ; count > 0 && next < s.n; count-- {
			m := s.order[next]
			next++
			pending++
			go func() {
				buf, err := s.fetch(ctx, m, key, 0, headerSize)
				ch <- response{m: m, buf: buf, err: err}
			}()
		}
	}
	t := &tally{errs: make([]error, s.n)}
	timer := time.NewTimer(s.o.HedgeDelay)
	defer timer.Stop()
	launch(1)
	begin := time.Now()
	for {
		if t.missing > s.n-l.readData() || pending == 0 {
			return header{}, 0, s.readError(key, l, t)
		}
		select {
		case <-ctx.Done():
			return header{}, 0, ctx.Err()
		case <-timer.C:
			// Do not wait for ever for a member to deny having the object.
			if next == s.n && t.missing > 0 && time.Since(begin) >= s.patience() {
				return header{}, 0, fmt.Errorf("spread: get %s: timed out waiting for %d members", key, pending)
			}
			launch(1)
			timer.Reset(s.o.HedgeDelay)
		case r := <-ch:
			pending--
			if r.err == nil {
				h, err := parseHeader(r.buf, l)
				if err == nil {
					if coded(key) {
						s.setHint(r.m, h.index)
					}
					s.remember(key, h.size)
					s.report(key, t)
					return h, r.m, nil
				}
				if !errors.Is(err, ErrCorrupt) {
					err = storage.Permanent(err)
				}
				r.err = err
			}
			t.add(r.m, r.err)
			if errors.Is(r.err, storage.ErrNotExist) {
				launch(s.n)
			} else {
				launch(1)
			}
		}
	}
}

// Get returns part of an object, rebuilding it from parity where needed.
func (s *Spread) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if mutable(key) {
		data, _, err := s.newest(ctx, key)
		if err != nil {
			return nil, err
		}
		n, err := storage.CheckRange(key, int64(len(data)), offset, length)
		if err != nil {
			return nil, err
		}
		return data[offset : offset+n], nil
	}
	size, cached := s.cachedSize(key)
	if !cached || length == 0 {
		h, _, err := s.probe(ctx, key)
		if err != nil {
			return nil, err
		}
		size = h.size
	}
	n, err := storage.CheckRange(key, size, offset, length)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return []byte{}, nil
	}
	return s.read(ctx, key, size, offset, n)
}

// want is the part of one data shard that a read needs.
type want struct {
	shard  int
	lo, hi int64 // shard-relative bytes
}

type request struct {
	m, expect int
	b0, b1    int64 // blocks, inclusive
	done      bool
	slow      bool
}

// reader gathers verified blocks until every wanted block can be produced.
type reader struct {
	s     *Spread
	key   string
	l     layout
	S     int64
	base  int64      // first block tracked
	got   [][][]byte // [shard index][block-base]
	wants []want
	reqs  []*request
	dead  []bool
	t     tally
	ch    chan response
	ctx   context.Context
}

func (r *reader) start(m, expect int, b0, b1 int64) {
	id := len(r.reqs)
	r.reqs = append(r.reqs, &request{m: m, expect: expect, b0: b0, b1: b1})
	off := headerSize + b0*stride
	end := headerSize + min((b1+1)*blockSize, r.S) + (b1+1)*sumSize
	go func() {
		buf, err := r.s.fetch(r.ctx, m, r.key, off, end-off)
		if err == nil && int64(len(buf)) != end-off {
			err = fmt.Errorf("%w: short read", ErrCorrupt)
		}
		select {
		case r.ch <- response{id: id, m: m, buf: buf, err: err}:
		case <-r.ctx.Done():
		}
	}()
}

func (r *reader) verified(b int64) int {
	c := 0
	for _, g := range r.got {
		if g[b-r.base] != nil {
			c++
		}
	}
	return c
}

// accept verifies the blocks in a response and works out which shard they are.
func (r *reader) accept(q *request, buf []byte) {
	n := len(r.got)
	index := -1
	bad := false
	for b := q.b0; b <= q.b1; b++ {
		size := min(blockSize, r.S-b*blockSize)
		from := (b - q.b0) * stride
		data := buf[from : from+size]
		sum := [sumSize]byte(buf[from+size : from+size+sumSize])
		if index < 0 {
			first := q.expect
			if r.l.data+r.l.parity == 1 {
				first = 0
			}
			for i := range n {
				if c := (first + i) % n; blockSum(c, b, data) == sum {
					index = c
					break
				}
			}
			if index < 0 {
				bad = true
				continue
			}
		} else if blockSum(index, b, data) != sum {
			bad = true
			continue
		}
		r.got[index][b-r.base] = data
	}
	if index >= 0 && coded(r.key) {
		r.s.setHint(q.m, index)
	}
	if bad {
		r.t.add(q.m, fmt.Errorf("%w: block checksum mismatch", ErrCorrupt))
	}
}

// more starts whatever further requests are needed, and reports whether every
// wanted block is already available.
func (r *reader) more() bool {
	need := 0
	lo, hi := int64(-1), int64(-1)
	satisfied := true
	for _, w := range r.wants {
		for b := w.lo / blockSize; b <= (w.hi-1)/blockSize; b++ {
			have := r.verified(b)
			if r.got[w.shard][b-r.base] != nil || have >= r.l.data {
				continue
			}
			satisfied = false
			pending, expected := 0, false
			seen := make([]bool, r.s.n)
			for _, q := range r.reqs {
				if !q.done && !q.slow && !seen[q.m] && q.b0 <= b && b <= q.b1 {
					seen[q.m] = true
					pending++
					expected = expected || r.l.data == 1 || q.expect == w.shard
				}
			}
			if expected {
				continue
			}
			if d := r.l.data - have - pending; d > 0 {
				need = max(need, d)
				if lo < 0 || b < lo {
					lo = b
				}
				hi = max(hi, b)
			}
		}
	}
	for _, m := range r.s.order {
		if need == 0 {
			break
		}
		if r.dead[m] || slices.ContainsFunc(r.reqs, func(q *request) bool {
			return q.m == m && q.b0 <= lo && hi <= q.b1
		}) {
			continue
		}
		r.start(m, r.s.hint(m), lo, hi)
		need--
	}
	return satisfied
}

func (s *Spread) read(ctx context.Context, key string, size, offset, n int64) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := s.layout(key)
	S := l.shardLen(size)
	r := &reader{
		s: s, key: key, l: l, S: S,
		dead: make([]bool, s.n),
		t:    tally{errs: make([]error, s.n)},
		ch:   make(chan response),
		ctx:  ctx,
	}
	if l.data == 1 {
		r.wants = []want{{0, offset, offset + n}}
	} else {
		for k := offset / S; k <= (offset+n-1)/S; k++ {
			r.wants = append(r.wants, want{int(k), max(offset-k*S, 0), min(offset+n-k*S, S)})
		}
	}
	first, last := int64(-1), int64(0)
	for _, w := range r.wants {
		if b := w.lo / blockSize; first < 0 || b < first {
			first = b
		}
		last = max(last, (w.hi-1)/blockSize)
	}
	r.base = first
	// Coded objects have one index per member; full copies are all index 0.
	r.got = make([][][]byte, l.data+l.parity)
	for i := range r.got {
		r.got[i] = make([][]byte, last-first+1)
	}

	used := make([]bool, s.n)
	for _, w := range r.wants {
		pick := -1
		for _, m := range s.order {
			if l.data == 1 || (!used[m] && s.hint(m) == w.shard) {
				pick = m
				break
			}
		}
		if pick >= 0 {
			used[pick] = true
			r.start(pick, s.hint(pick), w.lo/blockSize, (w.hi-1)/blockSize)
		}
	}

	timer := time.NewTimer(s.o.HedgeDelay)
	defer timer.Stop()
	for !r.more() {
		if r.t.missing > s.n-l.readData() || !slices.ContainsFunc(r.reqs, func(q *request) bool { return !q.done }) {
			err := s.readError(key, l, &r.t)
			s.forget(key)
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			for _, q := range r.reqs {
				q.slow = !q.done
			}
			timer.Reset(s.o.HedgeDelay)
		case resp := <-r.ch:
			q := r.reqs[resp.id]
			q.done = true
			if resp.err != nil {
				r.dead[resp.m] = true
				r.t.add(resp.m, resp.err)
			} else {
				r.accept(q, resp.buf)
			}
		}
	}

	out := make([]byte, 0, n)
	shards := make([][]byte, l.data+l.parity)
	for _, w := range r.wants {
		for b := w.lo / blockSize; b <= (w.hi-1)/blockSize; b++ {
			block := r.got[w.shard][b-r.base]
			if block == nil {
				for i := range shards {
					shards[i] = r.got[i][b-r.base]
				}
				var err error
				if block, err = s.rebuild(l, shards, w.shard); err != nil {
					return nil, err
				}
			}
			from := max(w.lo-b*blockSize, 0)
			to := min(w.hi-b*blockSize, int64(len(block)))
			out = append(out, block[from:to]...)
		}
	}
	s.report(key, &r.t)
	return out, nil
}

// rebuild recovers one data block from the blocks present in shards.
func (s *Spread) rebuild(l layout, shards [][]byte, want int) ([]byte, error) {
	if l.data == 1 {
		for _, b := range shards {
			if b != nil {
				return b, nil
			}
		}
		return nil, fmt.Errorf("spread: no copy of block")
	}
	if s.rs == nil {
		return nil, fmt.Errorf("spread: missing block and no parity")
	}
	tmp := slices.Clone(shards)
	if err := s.rs.ReconstructData(tmp); err != nil {
		return nil, fmt.Errorf("spread: reconstruct: %w", err)
	}
	return tmp[want], nil
}

// decode verifies a whole member object. Blocks that fail are nil. If the
// header is unusable the returned error says why.
func decode(buf []byte, l layout) (header, [][]byte, error) {
	h, err := parseHeader(buf, l)
	if err != nil {
		return h, nil, err
	}
	S := l.shardLen(h.size)
	if int64(len(buf))-headerSize < bodyLen(S) {
		return h, nil, fmt.Errorf("%w: truncated", ErrCorrupt)
	}
	blocks := make([][]byte, blockCount(S))
	for b := range blocks {
		n := min(blockSize, S-int64(b)*blockSize)
		from := headerSize + int64(b)*stride
		data := buf[from : from+n]
		if blockSum(h.index, int64(b), data) == [sumSize]byte(buf[from+n:from+n+sumSize]) {
			blocks[b] = data
		}
	}
	return h, blocks, nil
}

// copyOf is a fully verified full copy of an object.
type copyOf struct {
	data  []byte
	stamp int64
	raw   []byte
}

func decodeCopy(buf []byte) (copyOf, error) {
	l := layout{1, 0}
	h, blocks, err := decode(buf, l)
	if err != nil {
		return copyOf{}, err
	}
	data := make([]byte, 0, h.size)
	for _, b := range blocks {
		if b == nil {
			return copyOf{}, fmt.Errorf("%w: block checksum mismatch", ErrCorrupt)
		}
		data = append(data, b...)
	}
	return copyOf{data, h.stamp, buf}, nil
}

// newest reads every member's copy of an overwritable object and returns the
// valid one written last.
func (s *Spread) newest(ctx context.Context, key string) ([]byte, int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan response, s.n)
	for _, m := range s.order {
		go func() {
			buf, err := s.fetch(ctx, m, key, 0, -1)
			ch <- response{m: m, buf: buf, err: err}
		}()
	}
	t := &tally{errs: make([]error, s.n)}
	var best *copyOf
	timer := time.NewTimer(s.o.HedgeDelay)
	defer timer.Stop()
	expired := false
	begin := time.Now()
	// The newest write is on at least MinWrite members, so once this many have
	// answered, one of them has it. Before that a copy in hand may be an old one
	// from a member that missed the write, however long the others take: they are
	// waited for until they answer, fail or time out. Then stragglers get
	// HedgeDelay; while members only deny having a copy, the others get longer.
	// A member without a config may have been replaced after the write, so for
	// the config itself only copies count.
	quorum, copies := s.n-s.o.MinWrite+1, 0
	enough := func() bool {
		if best != nil {
			answered := copies
			if key != configKey {
				answered += t.missing
			}
			return expired && answered >= quorum
		}
		return expired && t.missing > 0 && time.Since(begin) >= s.patience()
	}
	for pending := s.n; pending > 0 && !enough(); {
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-timer.C:
			expired = true
			timer.Reset(s.o.HedgeDelay)
		case r := <-ch:
			pending--
			if r.err == nil {
				c, err := decodeCopy(r.buf)
				if err == nil {
					copies++
					if best == nil || c.stamp > best.stamp {
						best = &c
					}
					continue
				}
				r.err = err
			}
			t.add(r.m, r.err)
		}
	}
	if best != nil {
		s.report(key, t)
		return best.data, best.stamp, nil
	}
	if t.missing == s.n {
		return nil, 0, fmt.Errorf("spread: %s: %w", key, storage.ErrNotExist)
	}
	answered := 0
	for _, err := range t.errs {
		if err != nil {
			answered++
		}
	}
	if answered < s.n {
		return nil, 0, fmt.Errorf("spread: get %s: timed out waiting for members", key)
	}
	return nil, 0, s.failure("get", key, t.errs, t.transient == 0)
}

// Stat describes one object. ModTime is zero if no member reports one.
func (s *Spread) Stat(ctx context.Context, key string) (storage.Info, error) {
	if err := ctx.Err(); err != nil {
		return storage.Info{}, err
	}
	if mutable(key) {
		data, stamp, err := s.newest(ctx, key)
		if err != nil {
			return storage.Info{}, err
		}
		return storage.Info{Key: key, Size: int64(len(data)), ModTime: time.Unix(0, stamp)}, nil
	}
	h, m, err := s.probe(ctx, key)
	if err != nil {
		return storage.Info{}, err
	}
	info := storage.Info{Key: key, Size: h.size}
	i, err := call(ctx, s.o.HedgeDelay, func(ctx context.Context) (storage.Info, error) {
		return s.members[m].Stat(ctx, key)
	})
	if err == nil {
		info.ModTime = i.ModTime
	}
	return info, nil
}
