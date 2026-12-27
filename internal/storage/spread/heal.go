package spread

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"stowaway/internal/storage"
)

// MemberHealth is the state of one member.
type MemberHealth struct {
	Location  string
	Reachable bool
	Err       error // why the member could not be listed
	Objects   int64
	Bytes     int64 // stored bytes, including overhead
	Missing   int64 // objects on other members that this one lacks
}

// Health lists every member and compares them.
func (s *Spread) Health(ctx context.Context) ([]MemberHealth, error) {
	l := s.listAll(ctx, "", 0)
	union, errs := l.union, l.errs
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]MemberHealth, s.n)
	for m := range out {
		out[m] = MemberHealth{Location: s.members[m].Location(), Reachable: errs[m] == nil, Err: errs[m]}
	}
	for _, entries := range union {
		has := make([]bool, s.n)
		for _, e := range entries {
			has[e.m] = true
			out[e.m].Objects++
			out[e.m].Bytes += e.size
		}
		for m := range out {
			if out[m].Reachable && !has[m] {
				out[m].Missing++
			}
		}
	}
	return out, nil
}

// HealOptions controls Heal.
type HealOptions struct {
	DryRun   bool // report what would be written without writing
	Verify   bool // read every shard and also repair corrupt ones
	Progress func(done, total int64)
}

// HealReport says what Heal did, or with DryRun would do.
type HealReport struct {
	Objects       int64    // objects examined
	Repaired      int64    // member objects written
	Bytes         int64    // bytes written
	Unrecoverable []string // too few good shards on the reachable members
	Failed        []string // could not be repaired this time
	Unreachable   []int    // members that could not be listed, and were skipped
}

// Heal recreates missing (and with Verify, corrupt) shards on every reachable
// member, which also fills a member that was replaced by an empty one. The
// config is restored last, and only to members that are otherwise complete,
// because it is what marks a member as healed.
func (s *Spread) Heal(ctx context.Context, opts HealOptions) (HealReport, error) {
	var rep HealReport
	l := s.listAll(ctx, "", 0)
	union, errs := l.union, l.errs
	if err := ctx.Err(); err != nil {
		return rep, err
	}
	for m, err := range errs {
		if err != nil {
			rep.Unreachable = append(rep.Unreachable, m)
		}
	}
	if len(rep.Unreachable) == s.n {
		return rep, s.failure("heal", "", errs, false)
	}
	keys := make([]string, 0, len(union))
	for k := range union {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if i, ok := slices.BinarySearch(keys, configKey); ok {
		keys = append(slices.Delete(keys, i, i+1), configKey)
	}
	blocked := make([]bool, s.n) // members that are still incomplete
	unhealed := make([]bool, s.n)
	for m := range s.n {
		unhealed[m] = l.unhealed(m)
	}
	for i, key := range keys {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		present := make([]bool, s.n)
		for _, e := range union[key] {
			present[e.m] = true
		}
		var absent []int
		for m := range s.n {
			if errs[m] != nil || present[m] {
				continue
			}
			// With a member unreachable there may be objects we cannot see.
			if key == configKey && !opts.DryRun && (blocked[m] || len(rep.Unreachable) > 0) {
				rep.Failed = append(rep.Failed, fmt.Sprintf("%s: %s: not marked as healed, other objects may still be missing", key, s.name(m)))
				continue
			}
			absent = append(absent, m)
		}
		rep.Objects++
		switch {
		case opts.DryRun && !opts.Verify && !mutable(key):
			rep.Repaired += int64(len(absent))
		case len(absent) > 0 || opts.Verify || mutable(key):
			s.healObject(ctx, key, present, absent, unhealed, blocked, opts, &rep)
		}
		if opts.Progress != nil {
			opts.Progress(int64(i+1), int64(len(keys)))
		}
	}
	return rep, ctx.Err()
}

type stored struct {
	raw    []byte // whole member object, if read
	h      header
	valid  bool // header was readable
	blocks [][]byte
}

func (s *Spread) healObject(ctx context.Context, key string, present []bool, absent []int, unhealed, blocked []bool, opts HealOptions, rep *HealReport) {
	l := s.layout(key)
	have := make([]stored, s.n)
	transient, gone := false, false
	load := func(m int, whole bool) {
		n := int64(headerSize)
		if whole {
			n = -1
		}
		buf, err := s.fetch(ctx, m, key, 0, n)
		if err != nil {
			if errors.Is(err, storage.ErrNotExist) {
				gone = true
			} else {
				transient = true
			}
			return
		}
		if whole {
			h, blocks, err := decode(buf, l)
			have[m] = stored{raw: buf, h: h, valid: err == nil, blocks: blocks}
		} else {
			h, err := parseHeader(buf, l)
			have[m] = stored{h: h, valid: err == nil}
		}
	}

	var data []byte
	var stamp int64
	ok := false
	if mutable(key) {
		for _, m := range s.order {
			if !present[m] {
				continue
			}
			load(m, true)
			if c, err := decodeCopy(have[m].raw); err == nil && (!ok || c.stamp > stamp) {
				data, stamp, ok = c.data, c.stamp, true
			}
		}
	} else {
		// Read only as much as rebuilding takes, unless verifying; of the
		// other members, the header says which shard they hold.
		for _, m := range s.order {
			if !present[m] {
				continue
			}
			if ok && !opts.Verify {
				load(m, false)
				continue
			}
			load(m, true)
			if d, st, done := s.assemble(l, have); done {
				data, stamp, ok = d, st, true
			}
		}
	}
	// Listed but no longer there: it is being deleted. Do not bring it back.
	if gone {
		return
	}
	block := func() {
		for _, m := range absent {
			blocked[m] = true
		}
	}
	if !ok {
		// An object that Put accepted was on MinWrite members. If it cannot
		// have been, it is the remains of a failed write and nobody is
		// incomplete for lacking it.
		holders := 0
		for m := range s.n {
			if present[m] || unhealed[m] {
				holders++
			}
		}
		if holders >= s.o.MinWrite || transient || len(rep.Unreachable) > 0 {
			block()
		}
		if transient || len(rep.Unreachable) > 0 {
			rep.Failed = append(rep.Failed, fmt.Sprintf("%s: not enough shards available", key))
		} else {
			rep.Unrecoverable = append(rep.Unrecoverable, key)
		}
		return
	}
	shards, err := s.encode(l, data, stamp)
	if err != nil {
		block()
		rep.Failed = append(rep.Failed, fmt.Sprintf("%s: %v", key, err))
		return
	}

	// Members keep the shard they hold. The others get the unused indices.
	targets := slices.Clone(absent)
	index := make([]int, s.n)
	taken := make([]bool, len(shards))
	for m := range s.n {
		index[m] = -1
		if len(shards) == 1 {
			index[m] = 0
		} else if st := have[m]; st.valid && !taken[st.h.index] {
			index[m] = st.h.index
			taken[st.h.index] = true
		}
	}
	for m := range s.n {
		if !present[m] {
			continue
		}
		st := have[m]
		switch {
		case st.raw != nil && (index[m] < 0 || !bytes.Equal(st.raw, shards[index[m]])):
			if mutable(key) || opts.Verify || index[m] < 0 {
				targets = append(targets, m)
			}
		case st.raw == nil && index[m] < 0 && (opts.Verify || len(absent) > 0):
			targets = append(targets, m)
		}
	}
	// Assign free indices, giving each member its own position if possible.
	for _, m := range targets {
		if index[m] < 0 && !taken[m] {
			index[m], taken[m] = m, true
		}
	}
	for _, m := range targets {
		for i := 0; index[m] < 0; i++ {
			if !taken[i] {
				index[m], taken[i] = i, true
			}
		}
		shard := shards[index[m]]
		if !opts.DryRun {
			if err := s.put(ctx, m, key, shard); err != nil {
				blocked[m] = true
				rep.Failed = append(rep.Failed, fmt.Sprintf("%s: %s: %v", key, s.name(m), err))
				continue
			}
			if coded(key) {
				s.setHint(m, index[m])
			}
		}
		rep.Repaired++
		rep.Bytes += int64(len(shard))
	}
}

// assemble rebuilds an object from the whole shards read so far, if it can.
func (s *Spread) assemble(l layout, have []stored) ([]byte, int64, bool) {
	var h header
	found := false
	for _, st := range have {
		if st.valid && st.raw != nil {
			h, found = st.h, true
			break
		}
	}
	if !found {
		return nil, 0, false
	}
	S := l.shardLen(h.size)
	full := make([][]byte, l.data)
	for i := range full {
		full[i] = make([]byte, 0, S)
	}
	shards := make([][]byte, l.data+l.parity)
	for b := range blockCount(S) {
		clear(shards)
		distinct := 0
		for _, st := range have {
			if st.valid && st.h.size == h.size && st.blocks != nil && st.blocks[b] != nil && shards[st.h.index] == nil {
				shards[st.h.index] = st.blocks[b]
				distinct++
			}
		}
		if distinct < l.data {
			return nil, 0, false
		}
		for i := range full {
			block := shards[i]
			if block == nil {
				var err error
				if block, err = s.rebuild(l, shards, i); err != nil {
					return nil, 0, false
				}
			}
			full[i] = append(full[i], block...)
		}
	}
	data := slices.Concat(full...)
	return data[:h.size], h.stamp, true
}
