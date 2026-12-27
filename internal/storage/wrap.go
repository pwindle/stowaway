package storage

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// RetryOptions tunes WithRetry. The zero value uses sensible defaults.
type RetryOptions struct {
	Attempts int           // default 6
	Base     time.Duration // first delay, default 500ms, doubled each time
	Max      time.Duration // delay cap, default 30s
	OnRetry  func(op, key string, attempt int, err error)
}

type retrier struct {
	Backend
	o RetryOptions
}

// WithRetry retries failed operations with jittered exponential backoff.
// Missing objects, permanent errors, and cancellation are returned at once.
func WithRetry(b Backend, o RetryOptions) Backend {
	if o.Attempts <= 0 {
		o.Attempts = 6
	}
	if o.Base <= 0 {
		o.Base = 500 * time.Millisecond
	}
	if o.Max <= 0 {
		o.Max = 30 * time.Second
	}
	return &retrier{b, o}
}

func (r *retrier) do(ctx context.Context, op, key string, fn func() error) error {
	delay := r.o.Base
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || ctx.Err() != nil || errors.Is(err, ErrNotExist) ||
			errors.Is(err, ErrPermanent) {
			return err
		}
		if attempt >= r.o.Attempts {
			return fmt.Errorf("%s %s failed after %d attempts: %w", op, key, attempt, err)
		}
		if r.o.OnRetry != nil {
			r.o.OnRetry(op, key, attempt, err)
		}
		t := time.NewTimer(delay/2 + rand.N(delay/2+1))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		delay = min(delay*2, r.o.Max)
	}
}

func (r *retrier) Put(ctx context.Context, key string, data []byte) error {
	return r.do(ctx, "put", key, func() error { return r.Backend.Put(ctx, key, data) })
}

func (r *retrier) Get(ctx context.Context, key string, off, n int64) (out []byte, err error) {
	err = r.do(ctx, "get", key, func() (e error) {
		out, e = r.Backend.Get(ctx, key, off, n)
		return e
	})
	return out, err
}

func (r *retrier) Stat(ctx context.Context, key string) (out Info, err error) {
	err = r.do(ctx, "stat", key, func() (e error) {
		out, e = r.Backend.Stat(ctx, key)
		return e
	})
	return out, err
}

func (r *retrier) Delete(ctx context.Context, key string) error {
	return r.do(ctx, "delete", key, func() error { return r.Backend.Delete(ctx, key) })
}

// List buffers each attempt so that a retried listing never reports an object
// twice, and so that fn never sees a listing that later turned out incomplete.
func (r *retrier) List(ctx context.Context, prefix string, fn func(Info) error) error {
	var infos []Info
	err := r.do(ctx, "list", prefix, func() error {
		infos = infos[:0]
		return r.Backend.List(ctx, prefix, func(i Info) error {
			infos = append(infos, i)
			return nil
		})
	})
	if err != nil {
		return err
	}
	for _, i := range infos {
		if err := fn(i); err != nil {
			return err
		}
	}
	return nil
}

// Stats counts traffic, which is what providers bill for.
type Stats struct {
	Puts, Gets, Lists, Deletes atomic.Int64
	BytesUp, BytesDown         atomic.Int64
}

type counter struct {
	Backend
	s *Stats
}

// WithStats counts requests and bytes into s.
func WithStats(b Backend, s *Stats) Backend { return &counter{b, s} }

func (c *counter) Put(ctx context.Context, key string, data []byte) error {
	c.s.Puts.Add(1)
	err := c.Backend.Put(ctx, key, data)
	if err == nil {
		c.s.BytesUp.Add(int64(len(data)))
	}
	return err
}

func (c *counter) Get(ctx context.Context, key string, off, n int64) ([]byte, error) {
	c.s.Gets.Add(1)
	d, err := c.Backend.Get(ctx, key, off, n)
	c.s.BytesDown.Add(int64(len(d)))
	return d, err
}

func (c *counter) Stat(ctx context.Context, key string) (Info, error) {
	c.s.Gets.Add(1)
	return c.Backend.Stat(ctx, key)
}

func (c *counter) List(ctx context.Context, p string, fn func(Info) error) error {
	c.s.Lists.Add(1)
	return c.Backend.List(ctx, p, fn)
}

func (c *counter) Delete(ctx context.Context, key string) error {
	c.s.Deletes.Add(1)
	return c.Backend.Delete(ctx, key)
}

// Limiter is a byte-rate limiter shared by any number of transfers. A rate of
// zero or less means unlimited. The rate may change while in use.
type Limiter struct {
	mu   sync.Mutex
	rate float64 // bytes per second
	next time.Time
}

// NewLimiter returns a limiter that allows bytesPerSec.
func NewLimiter(bytesPerSec int64) *Limiter { return &Limiter{rate: float64(bytesPerSec)} }

// SetRate changes the limit for transfers that start from now on.
func (l *Limiter) SetRate(bytesPerSec int64) {
	l.mu.Lock()
	l.rate = float64(bytesPerSec)
	l.next = time.Time{}
	l.mu.Unlock()
}

// Wait reserves n bytes and sleeps until they may be sent.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	l.mu.Lock()
	if l.rate <= 0 {
		l.mu.Unlock()
		return ctx.Err()
	}
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	wait := l.next.Sub(now)
	l.next = l.next.Add(time.Duration(float64(n) / l.rate * float64(time.Second)))
	l.mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type limited struct {
	Backend
	up, down *Limiter
}

// WithLimits caps average upload and download rates. Either limiter may be nil.
// Limits apply per object, so short bursts of one object are possible.
func WithLimits(b Backend, up, down *Limiter) Backend { return &limited{b, up, down} }

func (l *limited) Put(ctx context.Context, key string, data []byte) error {
	if l.up != nil {
		if err := l.up.Wait(ctx, len(data)); err != nil {
			return err
		}
	}
	return l.Backend.Put(ctx, key, data)
}

func (l *limited) Get(ctx context.Context, key string, off, n int64) ([]byte, error) {
	d, err := l.Backend.Get(ctx, key, off, n)
	if err == nil && l.down != nil {
		err = l.down.Wait(ctx, len(d))
	}
	return d, err
}
