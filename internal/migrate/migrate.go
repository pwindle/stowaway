// Package migrate copies a whole repository from one storage to another. It
// works on the encrypted objects, so it needs no key, and it never changes the
// source.
package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"stowaway/internal/storage"
)

const (
	configKey = "config"
	workers   = 4
	maxPasses = 5
)

// ErrOccupied means the destination holds another backup.
var ErrOccupied = errors.New("the new destination already holds a different backup")

// Progress counts the objects of the current pass.
type Progress struct {
	ObjectsDone, ObjectsTotal int64
	BytesDone, BytesTotal     int64
}

// Options configures Copy.
type Options struct {
	Progress func(Progress) // may be nil; called after every object
}

// Result says what Copy did.
type Result struct {
	Objects int   `json:"objects"` // in the source at the end
	Copied  int   `json:"copied"`
	Bytes   int64 `json:"bytes"` // copied
}

// group orders objects so that nothing arrives before what it refers to. The
// config, which makes a destination count as a repository, comes last.
func group(key string) int {
	for i, p := range []string{"data/", "index/", "snapshots/", "keys/"} {
		if strings.HasPrefix(key, p) {
			return i
		}
	}
	if key == configKey {
		return 5
	}
	return 4
}

// list returns the size of every object worth copying. Locks belong to the
// processes using the source.
func list(ctx context.Context, b storage.Backend) (map[string]int64, error) {
	out := map[string]int64{}
	err := b.List(ctx, "", func(i storage.Info) error {
		if !strings.HasPrefix(i.Key, "locks/") {
			out[i.Key] = i.Size
		}
		return nil
	})
	return out, err
}

// Copy makes dst hold every object of src. It can be run again after an
// interruption: objects already there with the right size are left alone.
// It returns nil only after a fresh listing of both sides agrees.
func Copy(ctx context.Context, src, dst storage.Backend, o Options) (Result, error) {
	var res Result
	want, err := src.Get(ctx, configKey, 0, -1)
	if err != nil {
		return res, fmt.Errorf("reading the current backup: %w", err)
	}
	have, err := dst.Get(ctx, configKey, 0, -1)
	switch {
	case err == nil && !bytes.Equal(want, have):
		return res, ErrOccupied
	case err != nil && !errors.Is(err, storage.ErrNotExist):
		return res, fmt.Errorf("looking at the new destination: %w", err)
	}

	for pass := 0; ; pass++ {
		from, err := list(ctx, src)
		if err != nil {
			return res, fmt.Errorf("listing the current backup: %w", err)
		}
		to, err := list(ctx, dst)
		if err != nil {
			return res, fmt.Errorf("listing the new destination: %w", err)
		}
		var missing []string
		var total int64
		for key, size := range from {
			if got, ok := to[key]; !ok || got != size {
				missing = append(missing, key)
				total += size
			}
		}
		if len(missing) == 0 {
			res.Objects = len(from)
			return res, nil
		}
		if pass == maxPasses {
			return res, fmt.Errorf("%d objects still differ after %d passes (is something still writing to the old destination?)", len(missing), pass)
		}
		slices.SortFunc(missing, func(a, b string) int {
			if d := group(a) - group(b); d != 0 {
				return d
			}
			return strings.Compare(a, b)
		})
		p := Progress{ObjectsTotal: int64(len(missing)), BytesTotal: total}
		for len(missing) > 0 {
			n := 1
			for n < len(missing) && group(missing[n]) == group(missing[0]) {
				n++
			}
			if err := copyAll(ctx, src, dst, missing[:n], o, &p, &res); err != nil {
				return res, err
			}
			missing = missing[n:]
		}
	}
}

// copyAll copies one group of objects in parallel.
func copyAll(ctx context.Context, src, dst storage.Backend, keys []string, o Options, p *Progress, res *Result) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	next := make(chan string)
	for range min(workers, len(keys)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := range next {
				n, err := copyOne(ctx, src, dst, key)
				mu.Lock()
				switch {
				case err != nil:
					if first == nil {
						first = err
						cancel()
					}
				default:
					p.ObjectsDone++
					if n >= 0 {
						p.BytesDone += n
						res.Copied++
						res.Bytes += n
					}
					if o.Progress != nil {
						o.Progress(*p)
					}
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, key := range keys {
		select {
		case next <- key:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// copyOne returns the bytes copied, or -1 if the object no longer exists.
func copyOne(ctx context.Context, src, dst storage.Backend, key string) (int64, error) {
	data, err := src.Get(ctx, key, 0, -1)
	if errors.Is(err, storage.ErrNotExist) {
		return -1, nil // removed meanwhile; the next listing settles it
	}
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", key, err)
	}
	if err := verifyPack(key, data); err != nil {
		return 0, err
	}
	if err := dst.Put(ctx, key, data); err != nil {
		return 0, fmt.Errorf("writing %s: %w", key, err)
	}
	return int64(len(data)), nil
}

// verifyPack checks an object named after its own SHA-256, which packs are.
func verifyPack(key string, data []byte) error {
	parts := strings.Split(key, "/")
	name := parts[len(parts)-1]
	if (parts[0] != "data" && parts[0] != "trash") || len(name) != 2*sha256.Size {
		return nil
	}
	if parts[0] == "trash" && !slices.Contains(parts, "data") {
		return nil
	}
	if _, err := hex.DecodeString(name); err != nil {
		return nil
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != name {
		return fmt.Errorf("%s is damaged at the current destination: its content does not match its name", key)
	}
	return nil
}
