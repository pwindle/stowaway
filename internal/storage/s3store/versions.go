package s3store

// A versioned bucket, which every Backblaze B2 bucket is, keeps what a plain
// DELETE removes, and bills for it. Delete therefore removes every version of
// the object where the key may.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/minio/minio-go/v7"

	"stowaway/internal/storage"
)

const (
	versionsAuto = iota
	versionsAlways
	versionsNever
)

// errNoPurge means that this key or provider does not allow removing versions.
var errNoPurge = errors.New("removing old versions is not permitted")

func isB2(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.HasSuffix(strings.ToLower(host), ".backblazeb2.com")
}

// refused reports an answer saying that a request is not allowed or not
// supported, as opposed to one that failed this time.
func refused(err error) bool {
	e := minio.ToErrorResponse(err)
	switch e.Code {
	case "AccessDenied", "NotImplemented", "MethodNotAllowed", "UnsupportedOperation", "NotSupported":
		return true
	}
	return e.StatusCode == http.StatusForbidden || e.StatusCode == http.StatusMethodNotAllowed ||
		e.StatusCode == http.StatusNotImplemented
}

// versioned reports whether deletions should remove versions.
func (b *backend) versioned(ctx context.Context) (bool, error) {
	switch b.deleteVersions {
	case versionsAlways:
		return true, nil
	case versionsNever:
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.purge != nil {
		return *b.purge, nil
	}
	on := b.b2
	if !on {
		cfg, err := b.client.GetBucketVersioning(ctx, b.bucket)
		if err != nil && (!refused(err) || minio.ToErrorResponse(err).Code == minio.NoSuchBucket) {
			return false, err
		}
		// Suspended buckets still hold the versions made before.
		on = err == nil && (cfg.Status == minio.Enabled || cfg.Status == minio.Suspended)
	}
	b.purge = &on
	return on, nil
}

// removeVersions removes every version and delete marker of name. It reports
// whether there was any.
func (b *backend) removeVersions(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var found []minio.ObjectInfo
	seen := map[string]bool{}
	for obj := range b.client.ListObjectsIter(ctx, b.bucket, minio.ListObjectsOptions{
		Prefix: name, Recursive: true, WithVersions: true,
	}) {
		if obj.Err != nil {
			if refused(obj.Err) {
				return false, errors.Join(errNoPurge, obj.Err)
			}
			return false, obj.Err
		}
		// Keys come in order, so the object's own come before longer names.
		if obj.Key != name {
			break
		}
		if seen[obj.VersionID] {
			return false, errors.New("server repeats itself while listing versions")
		}
		seen[obj.VersionID] = true
		found = append(found, obj)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// The current one last: stopping half way must not bring back an older one.
	slices.SortStableFunc(found, func(a, z minio.ObjectInfo) int {
		switch {
		case a.IsLatest == z.IsLatest:
			return 0
		case z.IsLatest:
			return -1
		}
		return 1
	})
	for _, v := range found {
		err := b.client.RemoveObject(ctx, b.bucket, name, minio.RemoveObjectOptions{VersionID: v.VersionID})
		if err == nil {
			continue
		}
		switch e := minio.ToErrorResponse(err); {
		case e.StatusCode == http.StatusOK || e.StatusCode == http.StatusAccepted || e.Code == "NoSuchVersion":
		case refused(err):
			return true, errors.Join(errNoPurge, err)
		default:
			return true, err
		}
	}
	return len(found) > 0, nil
}

func (b *backend) Delete(ctx context.Context, key string) error {
	name, err := b.object(key)
	if err != nil {
		return err
	}
	on, err := b.versioned(ctx)
	if err != nil {
		return b.fail(ctx, "delete", key, err)
	}
	if on {
		found, err := b.removeVersions(ctx, name)
		switch {
		case errors.Is(err, errNoPurge) && b.deleteVersions == versionsAuto:
			// The key may still hide the object, which is all it is allowed.
		case err != nil:
			return b.fail(ctx, "delete", key, err)
		case found:
			return ctx.Err()
		default:
			// No versions. A plain delete now would only add a marker.
			if _, err := b.Stat(ctx, key); errors.Is(err, storage.ErrNotExist) {
				return nil
			} else if err != nil {
				return err
			}
		}
	}
	return b.remove(ctx, key, name)
}
