package spread

// Bounded member calls, and the rule that tells a member which lacks an object
// from one that was replaced by an empty store and not yet healed.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"stowaway/internal/storage"
)

// configKey is the object every initialised member holds. A member that lacks
// it while another has it was replaced or not fully healed: nothing it does not
// have is evidence that the object does not exist. Heal writes it last.
const configKey = "config"

// minRate is the slowest transfer, in bytes per second, that is still waited
// for. It is a variable so that tests can change it.
var minRate int64 = 16 << 10

var (
	// ErrUnhealed is reported to OnDegraded for a member that needs Heal.
	ErrUnhealed = errors.New("cannot trust what this member lacks: it has no config, so it may have been replaced or not fully healed; run heal")
	errTimeout  = errors.New("member did not answer in time")
)

// bound is how long one request moving n bytes may take.
func (s *Spread) bound(n int64) time.Duration {
	return s.o.MemberTimeout + time.Duration(float64(n)/float64(minRate)*float64(time.Second))
}

// call runs fn and gives up after limit, even if fn ignores its context. An
// abandoned fn may still finish later, so it must only use buffers that nothing
// else will change.
func call[T any](ctx context.Context, limit time.Duration, fn func(context.Context) (T, error)) (T, error) {
	cctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn(cctx)
		ch <- result{v, err}
	}()
	var zero T
	select {
	case r := <-ch:
		if r.err == nil {
			return r.v, nil
		}
		if ctx.Err() == nil && cctx.Err() != nil {
			return zero, fmt.Errorf("%w (%s)", errTimeout, limit)
		}
		return zero, r.err
	case <-cctx.Done():
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return zero, fmt.Errorf("%w (%s)", errTimeout, limit)
	}
}

func (s *Spread) put(ctx context.Context, m int, key string, data []byte) error {
	_, err := call(ctx, s.bound(int64(len(data))), func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.members[m].Put(ctx, key, data)
	})
	return err
}

// fetch is a member's Get. A "not found" from a member that cannot vouch for it
// is turned into an ordinary, retryable failure.
func (s *Spread) fetch(ctx context.Context, m int, key string, offset, length int64) ([]byte, error) {
	size := length
	if size < 0 { // whole objects: copies are small, shards at most this
		size = 1 << 20
		if coded(key) {
			size = 64 << 20
		}
	}
	buf, err := call(ctx, s.bound(size), func(ctx context.Context) ([]byte, error) {
		return s.members[m].Get(ctx, key, offset, length)
	})
	if errors.Is(err, storage.ErrNotExist) && key != configKey && !s.vouches(ctx, m) {
		return nil, ErrUnhealed
	}
	return buf, err
}

// hasConfig reports whether member m holds the config. A yes is remembered.
func (s *Spread) hasConfig(ctx context.Context, m int) (bool, error) {
	s.mu.Lock()
	known := s.healed[m]
	s.mu.Unlock()
	if known {
		return true, nil
	}
	_, err := call(ctx, s.o.MemberTimeout, func(ctx context.Context) (storage.Info, error) {
		return s.members[m].Stat(ctx, configKey)
	})
	switch {
	case errors.Is(err, storage.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	s.mu.Lock()
	s.healed[m] = true
	s.mu.Unlock()
	return true, nil
}

// vouches reports whether "not found" from member m is evidence of absence:
// it has the config, or no member has one (nothing was initialised yet). When
// that cannot be established the answer is no.
func (s *Spread) vouches(ctx context.Context, m int) bool {
	has, err := s.hasConfig(ctx, m)
	if err != nil || has {
		return has
	}
	others := make(chan bool, s.n) // false: that member lacks it too
	for i := range s.n {
		if i != m {
			go func() {
				has, err := s.hasConfig(ctx, i)
				others <- has || err != nil
			}()
		}
	}
	for range s.n - 1 {
		if <-others {
			return false
		}
	}
	return true
}

func (s *Spread) forgetHealed() {
	s.mu.Lock()
	clear(s.healed)
	s.mu.Unlock()
}
