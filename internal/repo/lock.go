package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/storage"
)

// Locks are advisory: several backups may run at once, but not together with a
// prune. Prune deletes nothing until a grace period has passed and it has checked
// again that no snapshot needs it, so a lock matters only to a backup that takes
// longer than that, such as one on a laptop that sleeps for a week: before it
// writes its snapshot, it makes sure that it was not taken for dead.
const (
	lockShared    = "backup"
	lockExclusive = "exclusive"
	lockRefresh   = 5 * time.Minute
	lockStale     = 30 * time.Minute
)

type lockInfo struct {
	Kind    string    `json:"kind"`
	Host    string    `json:"host"`
	Machine string    `json:"machine,omitempty"`
	PID     int       `json:"pid"`
	Process string    `json:"process"` // random per process: PIDs get reused
	Since   time.Time `json:"since"`
	Renewed time.Time `json:"renewed"`
}

var processID = crypto.RandomHex(8)

// errLostLock means that another process judged this one dead.
var errLostLock = errors.New("the lock on the repository was removed by another computer, probably because this one was asleep; the operation will succeed when run again")

type heldLock struct {
	r        *Repo
	id, name string
	info     lockInfo
	renewed  atomic.Int64 // Unix time by the system clock, which goes on during sleep
	stop     func()
}

// check makes sure that the lock is still there. The computer may have slept so
// long that others took it for dead and deleted what looked unused to them, and
// the regular renewal has not noticed yet. Call it before anything that relies
// on nobody else having worked meanwhile.
func (h *heldLock) check(ctx context.Context) error {
	if h == nil {
		return nil // a dry run
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if time.Since(time.Unix(h.renewed.Load(), 0)) > lockStale {
		return errLostLock
	}
	_, err := h.r.be.Stat(ctx, h.name)
	if errors.Is(err, storage.ErrNotExist) {
		return errLostLock
	} else if err != nil {
		return fmt.Errorf("looking at the lock on the repository: %w", err)
	}
	return nil
}

func (h *heldLock) release() {
	if h != nil {
		h.stop()
	}
}

func (r *Repo) writeLock(ctx context.Context, h *heldLock) error {
	h.info.Renewed = r.now()
	js, err := json.Marshal(h.info)
	if err != nil {
		return err
	}
	at := time.Now().Unix()
	if err := r.be.Put(ctx, h.name, r.keys.SealMeta("lock", h.id, js)); err != nil {
		return err
	}
	h.renewed.Store(at)
	return nil
}

// lock takes a lock and keeps it fresh until it is released. The returned
// context is cancelled if the lock is lost.
func (r *Repo) lock(ctx context.Context, kind string) (context.Context, *heldLock, error) {
	host, _ := os.Hostname()
	id := crypto.RandomHex(16)
	h := &heldLock{r: r, id: id, name: "locks/" + id,
		info: lockInfo{Kind: kind, Host: host, Machine: r.machine, PID: os.Getpid(), Process: processID, Since: r.now()}}
	release := func() {
		// Must work after ctx was cancelled. Failure is fine: locks expire.
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := r.be.Delete(c, h.name); err != nil {
			r.warn("could not remove the lock, it will expire by itself: %v", err)
		}
	}
	// Write first, then look. If two processes do this at the same moment, each
	// sees the other and both give up, which is safe.
	before := r.now()
	if err := r.writeLock(ctx, h); err != nil {
		return nil, nil, fmt.Errorf("locking the repository: %w", err)
	}
	r.compareClocks(ctx, h.name, before)
	if err := r.conflicts(ctx, h); err != nil {
		release()
		return nil, nil, err
	}

	lctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(lockRefresh)
		defer t.Stop()
		last := time.Now()
		for {
			select {
			case <-lctx.Done():
				return
			case <-t.C:
			}
			if _, err := r.be.Stat(lctx, h.name); errors.Is(err, storage.ErrNotExist) {
				cancel(errLostLock)
				return
			}
			if err := r.writeLock(lctx, h); err == nil {
				last = time.Now()
			} else if time.Since(last) > lockStale/2 {
				cancel(fmt.Errorf("could not renew the lock on the repository: %w", err))
				return
			}
		}
	}()
	h.stop = func() {
		cancel(nil)
		wg.Wait()
		release()
	}
	return lctx, h, nil
}

// conflicts returns a *LockedError if a live lock rules out h.
func (r *Repo) conflicts(ctx context.Context, h *heldLock) error {
	others, err := r.liveLocks(ctx, h.name)
	if err != nil {
		return err
	}
	for _, o := range others {
		if h.info.Kind == lockExclusive || o.Kind != lockShared {
			return &LockedError{Host: o.Host, PID: o.PID, Since: o.Since, Kind: o.Kind}
		}
	}
	return nil
}

// liveLocks returns the locks of others and removes stale ones.
func (r *Repo) liveLocks(ctx context.Context, own string) (map[string]lockInfo, error) {
	infos := map[string]storage.Info{}
	if err := r.be.List(ctx, "locks/", func(i storage.Info) error {
		infos[i.Key] = i
		return nil
	}); err != nil {
		return nil, err
	}
	out := map[string]lockInfo{}
	for key, in := range infos {
		if key == own {
			continue
		}
		b, err := r.be.Get(ctx, key, 0, -1)
		if errors.Is(err, storage.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		var l lockInfo
		p, err := r.keys.OpenMeta("lock", key[len("locks/"):], b)
		if err != nil || json.Unmarshal(p, &l) != nil {
			// Not written by a key holder (or half a test object): ignore it, or
			// anyone with write access could block pruning for ever.
			continue
		}
		if r.stale(l, in, infos[own]) {
			_ = r.be.Delete(ctx, key)
			continue
		}
		out[key] = l
	}
	return out, nil
}

func (r *Repo) stale(l lockInfo, in, own storage.Info) bool {
	// A copied or shared cache folder gives two computers the same machine ID.
	host, _ := os.Hostname()
	if l.Machine != "" && l.Machine == r.machine && l.Host == host && l.Process != processID && (l.PID == os.Getpid() || !processAlive(l.PID)) {
		return true
	}
	// Prefer the provider's clock for both, since computers' clocks differ.
	if !own.ModTime.IsZero() && !in.ModTime.IsZero() {
		return own.ModTime.Sub(in.ModTime) > lockStale
	}
	return r.now().Sub(l.Renewed) > lockStale
}

// BreakLocks removes locks left by dead processes and returns how many. With
// force it removes every lock; use that only when nothing else is running.
func (r *Repo) BreakLocks(ctx context.Context, force bool) (int, error) {
	before, err := r.listNames(ctx, "locks")
	if err != nil {
		return 0, err
	}
	if force {
		for i, n := range before {
			if err := r.be.Delete(ctx, "locks/"+n); err != nil {
				return i, err
			}
		}
		return len(before), nil
	}
	if _, err := r.liveLocks(ctx, ""); err != nil {
		return 0, err
	}
	after, err := r.listNames(ctx, "locks")
	return len(before) - len(after), err
}
