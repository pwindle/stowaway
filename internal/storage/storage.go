// Package storage defines the small contract every storage provider must meet.
//
// Everything that reaches a Backend is already encrypted. A Backend is a dumb,
// untrusted key/value store: it never sees plaintext, file names, or keys.
//
// Object keys are slash-separated, use only [a-z0-9._/-], never start or end
// with a slash, and never contain "." or ".." segments. With the exception of
// lock objects, keys are written once and never overwritten with different
// content, so eventual consistency on overwrite is not a concern.
package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotExist is returned (possibly wrapped) by Get and Stat for a missing key.
var ErrNotExist = errors.New("object does not exist")

// ErrPermanent marks an error that retrying cannot fix: bad credentials,
// missing bucket, quota exhausted. Wrap it with Permanent.
var ErrPermanent = errors.New("permanent storage error")

// Permanent wraps err so that the retry layer gives up immediately. The message
// stays the same: people read it, and "permanent" means nothing to them.
func Permanent(err error) error {
	if err == nil || errors.Is(err, ErrPermanent) {
		return err
	}
	return permanent{err}
}

type permanent struct{ error }

func (p permanent) Unwrap() []error { return []error{ErrPermanent, p.error} }

// Info describes a stored object.
type Info struct {
	Key     string
	Size    int64
	ModTime time.Time // zero if the provider does not report it
}

// Backend is implemented by every storage provider. Implementations must be
// safe for concurrent use.
type Backend interface {
	// Put stores data under key, replacing any existing object. It must be
	// atomic: a reader sees the old object, no object, or the complete new one,
	// never a truncated one, even if the process or connection dies midway.
	// Put must not retain or modify data after returning, and must not return
	// nil until the provider has acknowledged the complete object.
	Put(ctx context.Context, key string, data []byte) error

	// Get returns length bytes starting at offset. length < 0 means "to the
	// end". Asking for bytes past the end of the object is an error: a short
	// read must never be returned as success. Report it with Permanent (see
	// CheckRange) so that the retry layer does not wait on it.
	Get(ctx context.Context, key string, offset, length int64) ([]byte, error)

	// Stat describes one object, or returns ErrNotExist.
	Stat(ctx context.Context, key string) (Info, error)

	// List calls fn for every object whose key starts with prefix, in any
	// order. An incomplete listing must return an error: silently missing
	// objects would lead to data loss. If fn returns an error, List stops and
	// returns it. A prefix matching nothing is not an error.
	List(ctx context.Context, prefix string, fn func(Info) error) error

	// Delete removes key. Deleting a missing key succeeds.
	Delete(ctx context.Context, key string) error

	// Location describes the destination for humans. It must not contain secrets.
	Location() string

	Close() error
}

// ValidKey reports whether key meets the rules in the package comment.
func ValidKey(key string) bool {
	if key == "" || len(key) > 512 {
		return false
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-', c == '/':
		default:
			return false
		}
	}
	return true
}

// CheckRange validates a Get range against an object's size and returns the
// absolute length to read. A bad range is a permanent error: the object is
// shorter than expected, and asking again will not make it longer.
func CheckRange(key string, size, offset, length int64) (int64, error) {
	if offset < 0 || offset > size {
		return 0, Permanent(fmt.Errorf("%s: offset %d outside object of %d bytes", key, offset, size))
	}
	if length < 0 {
		return size - offset, nil
	}
	if length > size-offset {
		return 0, Permanent(fmt.Errorf("%s: range %d+%d outside object of %d bytes", key, offset, length, size))
	}
	return length, nil
}
