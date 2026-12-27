package storage_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

func TestMem(t *testing.T) { storagetest.Run(t, storage.NewMem()) }

func TestRetryMem(t *testing.T) {
	m := storage.NewMem()
	var n atomic.Int64
	m.SetHook(func(op, key string) error {
		if n.Add(1)%3 == 1 {
			return errors.New("flaky")
		}
		return nil
	})
	storagetest.Run(t, storage.WithRetry(m, storage.RetryOptions{Base: time.Microsecond, Attempts: 50}))
}

func TestRetryStopsOnPermanent(t *testing.T) {
	m := storage.NewMem()
	calls := 0
	m.SetHook(func(op, key string) error { calls++; return storage.Permanent(errors.New("bad key")) })
	b := storage.WithRetry(m, storage.RetryOptions{Base: time.Hour})
	if err := b.Put(context.Background(), "a", nil); !errors.Is(err, storage.ErrPermanent) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestLimiter(t *testing.T) {
	l := storage.NewLimiter(1 << 20)
	start := time.Now()
	for i := 0; i < 5; i++ {
		if err := l.Wait(context.Background(), 1<<17); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 400*time.Millisecond || d > 2*time.Second {
		t.Fatalf("5 x 128 KiB at 1 MiB/s took %v, want about 0.5s", d)
	}
}
