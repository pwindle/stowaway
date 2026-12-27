package app

import (
	"context"

	"stowaway/internal/storage"
)

// quiet removes a destination's secrets from the errors of its storage, which
// may quote whatever the server or plugin answered. Errors end up in the job
// history, the state file and the logs.
type quiet struct {
	storage.Backend
	secrets map[string]string
}

func (q quiet) Put(ctx context.Context, key string, data []byte) error {
	return redact(q.Backend.Put(ctx, key, data), q.secrets)
}

func (q quiet) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	b, err := q.Backend.Get(ctx, key, offset, length)
	return b, redact(err, q.secrets)
}

func (q quiet) Stat(ctx context.Context, key string) (storage.Info, error) {
	i, err := q.Backend.Stat(ctx, key)
	return i, redact(err, q.secrets)
}

func (q quiet) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	return redact(q.Backend.List(ctx, prefix, fn), q.secrets)
}

func (q quiet) Delete(ctx context.Context, key string) error {
	return redact(q.Backend.Delete(ctx, key), q.secrets)
}

func (q quiet) Close() error { return redact(q.Backend.Close(), q.secrets) }
