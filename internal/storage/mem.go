package storage

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Mem is an in-memory Backend for tests.
type Mem struct {
	mu     sync.RWMutex
	objs   map[string]memObj
	before func(op, key string) error
}

type memObj struct {
	data []byte
	mod  time.Time
}

// NewMem returns an empty in-memory backend.
func NewMem() *Mem { return &Mem{objs: map[string]memObj{}} }

// SetHook sets a function to run before every operation ("put", "get", "stat",
// "list", "delete"). An error from it aborts the operation. nil removes it. It
// may be called while operations run.
func (m *Mem) SetHook(f func(op, key string) error) {
	m.mu.Lock()
	m.before = f
	m.mu.Unlock()
}

func (m *Mem) hook(ctx context.Context, op, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.RLock()
	before := m.before
	m.mu.RUnlock()
	if before != nil {
		return before(op, key)
	}
	return nil
}

func (m *Mem) Put(ctx context.Context, key string, data []byte) error {
	if !ValidKey(key) {
		return Permanent(fmt.Errorf("invalid key %q", key))
	}
	if err := m.hook(ctx, "put", key); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = memObj{data: bytes.Clone(data), mod: time.Now()}
	return nil
}

func (m *Mem) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	if err := m.hook(ctx, "get", key); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	o, ok := m.objs[key]
	if !ok {
		return nil, fmt.Errorf("%s: %w", key, ErrNotExist)
	}
	n, err := CheckRange(key, int64(len(o.data)), offset, length)
	if err != nil {
		return nil, err
	}
	return append([]byte{}, o.data[offset:offset+n]...), nil
}

func (m *Mem) Stat(ctx context.Context, key string) (Info, error) {
	if err := m.hook(ctx, "stat", key); err != nil {
		return Info{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	o, ok := m.objs[key]
	if !ok {
		return Info{}, fmt.Errorf("%s: %w", key, ErrNotExist)
	}
	return Info{Key: key, Size: int64(len(o.data)), ModTime: o.mod}, nil
}

func (m *Mem) List(ctx context.Context, prefix string, fn func(Info) error) error {
	if err := m.hook(ctx, "list", prefix); err != nil {
		return err
	}
	m.mu.RLock()
	infos := []Info{}
	for k, o := range m.objs {
		if strings.HasPrefix(k, prefix) {
			infos = append(infos, Info{Key: k, Size: int64(len(o.data)), ModTime: o.mod})
		}
	}
	m.mu.RUnlock()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Key < infos[j].Key })
	for _, in := range infos {
		if err := fn(in); err != nil {
			return err
		}
	}
	return nil
}

func (m *Mem) Delete(ctx context.Context, key string) error {
	if err := m.hook(ctx, "delete", key); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func (m *Mem) Location() string { return "memory" }
func (m *Mem) Close() error     { return nil }

// Mutate lets a test corrupt an object in place.
func (m *Mem) Mutate(key string, fn func([]byte) []byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	if ok {
		o.data = fn(bytes.Clone(o.data))
		m.objs[key] = o
	}
	return ok
}
