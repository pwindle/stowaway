package spread

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"stowaway/internal/storage"
)

type entry struct {
	m    int
	size int64
	mod  time.Time
}

// listOne lists one member, giving up if it makes no progress for
// MemberTimeout, even if it ignores its context.
func (s *Spread) listOne(ctx context.Context, m int, prefix string) ([]storage.Info, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idle atomic.Bool
	timer := time.AfterFunc(s.o.MemberTimeout, func() {
		idle.Store(true)
		cancel()
	})
	defer timer.Stop()
	var infos []storage.Info // read only once the listing has returned
	done := make(chan error, 1)
	go func() {
		done <- s.members[m].List(ctx, prefix, func(i storage.Info) error {
			timer.Reset(s.o.MemberTimeout)
			infos = append(infos, i)
			return nil
		})
	}()
	var err error
	select {
	case err = <-done:
		if err == nil {
			return infos, nil
		}
	case <-ctx.Done():
		err = ctx.Err()
	}
	if idle.Load() {
		err = fmt.Errorf("%w: listing made no progress for %s", errTimeout, s.o.MemberTimeout)
	}
	return nil, err
}

// listing is what listAll found.
type listing struct {
	union  map[string][]entry
	errs   []error // by member
	config []bool  // by member: it answered and holds the config
}

// unhealed reports whether member m answered but was replaced or is not fully
// healed: it has no config although another member does.
func (l *listing) unhealed(m int) bool {
	return l.errs[m] == nil && !l.config[m] && slices.Contains(l.config, true)
}

// listAll lists every member. Once enough healed members have answered,
// stragglers get a limited grace period and are then counted as failed. With
// enough == 0 it waits for all of them.
func (s *Spread) listAll(ctx context.Context, prefix string, enough int) listing {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		m      int
		config bool
		infos  []storage.Info
		err    error
	}
	ch := make(chan result, s.n)
	begin := time.Now()
	for m := range s.members {
		go func() {
			// Before listing: a heal finishing in between must not make a
			// partial listing look complete.
			has, err := s.hasConfig(ctx, m)
			var infos []storage.Info
			if err == nil {
				infos, err = s.listOne(ctx, m, prefix)
			}
			ch <- result{m, has, infos, err}
		}()
	}
	l := listing{union: map[string][]entry{}, errs: make([]error, s.n), config: make([]bool, s.n)}
	answered := make([]bool, s.n)
	unanswered := func(err error) {
		for m := range l.errs {
			if !answered[m] {
				l.errs[m] = err
			}
		}
	}
	ok := 0
	var grace <-chan time.Time
	for pending := s.n; pending > 0; pending-- {
		select {
		case r := <-ch:
			answered[r.m] = true
			if r.err != nil {
				l.errs[r.m] = r.err
				continue
			}
			l.config[r.m] = r.config
			if r.config {
				ok++
			}
			for _, i := range r.infos {
				l.union[i.Key] = append(l.union[i.Key], entry{r.m, i.Size, i.ModTime})
			}
			if enough > 0 && ok == enough && grace == nil {
				grace = time.After(max(s.o.HedgeDelay, time.Since(begin)))
			}
		case <-grace:
			unanswered(fmt.Errorf("%w: listing timed out", errTimeout))
			return l
		case <-ctx.Done():
			unanswered(ctx.Err())
			return l
		}
	}
	return l
}

// solve finds the object size from the lengths of its member objects, or
// reports that they do not determine it.
func (s *Spread) solve(l layout, entries []entry) (int64, bool) {
	lens := make([]int64, 0, len(entries))
	for _, e := range entries {
		lens = append(lens, e.size)
	}
	slices.Sort(lens)
	if l.data == 1 {
		S, ok := shardLenOfBody(lens[0] - headerSize)
		return S, ok && lens[0] == lens[len(lens)-1]
	}
	lens = slices.Compact(lens)
	var size int64
	found := false
	for i, a := range lens {
		for _, b := range lens[i+1:] {
			d, ok := s.diffs[b-a]
			if !ok {
				return 0, false
			}
			S, ok := shardLenOfBody(b - headerSize - d.d*s.weights[d.long])
			v := int64(l.data)*S - d.d
			if !ok || v < 0 || l.shardLen(v) != S || (found && v != size) {
				return 0, false
			}
			size, found = v, true
		}
	}
	return size, found
}

// List reports the union of the members' objects with their original sizes. It
// fails if so many members cannot be listed that an object could be overlooked.
func (s *Spread) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	// An accepted object is on at least MinWrite members, so the union can only
	// miss it if all of those are unavailable.
	allowed := min(s.o.MinWrite-1, s.o.Parity)
	l := s.listAll(ctx, prefix, s.n-allowed)
	if err := ctx.Err(); err != nil {
		return err
	}
	union, errs := l.union, l.errs
	initialised := slices.Contains(l.config, true)
	var unhealed []int
	for m := range errs {
		if l.unhealed(m) {
			unhealed = append(unhealed, m)
		}
	}
	for _, m := range unhealed {
		errs[m] = ErrUnhealed
	}
	failed, permanent := 0, 0
	for _, err := range errs {
		if err != nil {
			failed++
			if errors.Is(err, storage.ErrPermanent) || errors.Is(err, ErrUnhealed) {
				permanent++
			}
		}
	}
	// Without a config anywhere we have seen, a reachable member that is empty
	// cannot be told from a replaced one.
	if failed > allowed || (!initialised && failed > 0) {
		return s.failure("list", prefix, errs, permanent > allowed)
	}

	keys := make([]string, 0, len(union))
	for k := range union {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	infos := make([]storage.Info, len(keys))
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		slots    = make(chan struct{}, 8)
	)
	for i, key := range keys {
		entries := union[key]
		info := &infos[i]
		info.Key = key
		for _, e := range entries {
			if e.mod.After(info.ModTime) {
				info.ModTime = e.mod
			}
		}
		if size, ok := s.solve(s.layout(key), entries); ok {
			info.Size = size
			// Cache only what every member agrees on: a size worked out from
			// a damaged copy would cut later reads short.
			if len(entries) == s.n {
				s.remember(key, size)
			}
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			var err error
			if mutable(key) {
				var data []byte
				data, _, err = s.newest(ctx, key)
				info.Size = int64(len(data))
			} else {
				var h header
				h, _, err = s.probe(ctx, key)
				info.Size = h.size
			}
			if errors.Is(err, storage.ErrNotExist) {
				info.Key = "" // deleted since it was listed, or never complete
			} else if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	for m, err := range errs {
		if err != nil {
			s.degraded(m, "list", prefix, err)
		}
	}
	for _, info := range infos {
		if info.Key == "" {
			continue
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}
