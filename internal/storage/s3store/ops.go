package s3store

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"

	"stowaway/internal/storage"
)

var errStalled = errors.New("transfer stalled: no data moved for too long")

// object returns the name of key in the bucket.
func (b *backend) object(key string) (string, error) {
	if !storage.ValidKey(key) {
		return "", storage.Permanent(fmt.Errorf("s3: invalid key %q", key))
	}
	return b.prefix + key, nil
}

// body feeds an upload from the caller's slice. The HTTP transport can still
// be reading after a request has returned (a server may reject an upload
// early), so release cuts it off before Put gives the slice back.
type body struct {
	mu    sync.Mutex
	data  []byte
	off   int
	done  bool
	timer *time.Timer // stall watchdog, running while data is being sent
	stall time.Duration
	abort func()
}

func (r *body) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return 0, errors.New("upload already finished")
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	if r.off == len(r.data) {
		// From here on the response header timeout applies.
		r.stopTimer()
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
	if r.timer == nil {
		r.timer = time.AfterFunc(r.stall, r.abort)
	} else {
		r.timer.Reset(r.stall)
	}
	return n, nil
}

func (r *body) stopTimer() {
	if r.timer != nil {
		r.timer.Stop()
	}
}

func (r *body) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopTimer()
	r.done, r.data = true, nil
}

func (b *backend) Put(ctx context.Context, key string, data []byte) error {
	name, err := b.object(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if int64(len(data)) > maxPut {
		return storage.Permanent(fmt.Errorf("s3: %s: %d bytes is too large for one upload", key, len(data)))
	}
	// The server checks both digests against what it received.
	md5sum := md5.Sum(data)
	shasum := sha256.Sum256(data)

	opts := minio.PutObjectOptions{
		ContentType:          "application/octet-stream",
		DisableContentSha256: true, // no streaming signature; the hash below is signed instead
	}
	if b.class != "" && strings.HasPrefix(key, "data/") {
		opts.StorageClass = b.class
	}

	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r := &body{data: data, stall: b.stall, abort: func() { cancel(errStalled) }}
	defer r.release()

	core := minio.Core{Client: b.client}
	_, err = core.PutObject(wctx, b.bucket, name, r, int64(len(data)),
		base64.StdEncoding.EncodeToString(md5sum[:]), hex.EncodeToString(shasum[:]), opts)
	if err != nil {
		if context.Cause(wctx) == errStalled {
			err = errStalled
		}
		return b.fail(ctx, "put", key, err)
	}
	return nil
}

// getObject issues one GET. byteRange is the Range header, or "" for none.
func (b *backend) getObject(ctx context.Context, name, byteRange string) (io.ReadCloser, minio.ObjectInfo, http.Header, error) {
	opts := minio.GetObjectOptions{}
	if byteRange != "" {
		opts.Set("Range", byteRange)
	}
	core := minio.Core{Client: b.client}
	return core.GetObject(ctx, b.bucket, name, opts)
}

func isBadRange(err error) bool {
	e := minio.ToErrorResponse(err)
	return e.StatusCode == http.StatusRequestedRangeNotSatisfiable || e.Code == "InvalidRange"
}

// parseContentRange reads "bytes first-last/total".
func parseContentRange(s string) (first, last, total int64, ok bool) {
	s, ok = strings.CutPrefix(s, "bytes ")
	span, size, ok2 := strings.Cut(s, "/")
	a, z, ok3 := strings.Cut(span, "-")
	if !ok || !ok2 || !ok3 {
		return 0, 0, 0, false
	}
	var e1, e2, e3 error
	first, e1 = strconv.ParseInt(a, 10, 64)
	last, e2 = strconv.ParseInt(z, 10, 64)
	total, e3 = strconv.ParseInt(size, 10, 64)
	ok = e1 == nil && e2 == nil && e3 == nil && first >= 0 && last >= first && total > last
	return first, last, total, ok
}

// contentLength returns -1 if the server did not say.
func contentLength(h http.Header) int64 {
	n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func (b *backend) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	name, err := b.object(key)
	if err != nil {
		return nil, err
	}
	if offset < 0 || length > math.MaxInt64-offset {
		return nil, storage.Permanent(fmt.Errorf("s3: %s: invalid range %d+%d", key, offset, length))
	}
	// An empty range cannot be expressed in HTTP; only check it is in bounds.
	if length == 0 {
		info, err := b.Stat(ctx, key)
		if err != nil {
			return nil, err
		}
		if _, err := storage.CheckRange(key, info.Size, offset, 0); err != nil {
			return nil, err
		}
		return []byte{}, nil
	}

	byteRange := ""
	switch {
	case length > 0:
		byteRange = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	case offset > 0:
		byteRange = fmt.Sprintf("bytes=%d-", offset)
	}

	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	rc, _, h, err := b.getObject(wctx, name, byteRange)
	if err != nil {
		if byteRange != "" && isBadRange(err) {
			// Find out whether the range or the server is at fault.
			info, serr := b.Stat(ctx, key)
			if serr != nil {
				return nil, serr
			}
			n, cerr := storage.CheckRange(key, info.Size, offset, length)
			if cerr != nil {
				return nil, cerr
			}
			if n == 0 {
				return []byte{}, nil
			}
		}
		return nil, b.fail(ctx, "get", key, err)
	}
	defer rc.Close()

	broken := func(format string, args ...any) ([]byte, error) {
		return nil, fmt.Errorf("s3: get %s: "+format, append([]any{key}, args...)...)
	}
	size := contentLength(h)
	want := size
	if byteRange == "" {
		if h.Get("Content-Range") != "" {
			return broken("server sent part of the object although all of it was requested")
		}
		if size < 0 {
			return broken("server did not say how large the object is")
		}
	} else {
		header := h.Get("Content-Range")
		if header == "" { // 200 instead of 206
			if size >= 0 {
				if _, err := storage.CheckRange(key, size, offset, length); err != nil {
					return nil, err
				}
			}
			return broken("server ignored the range request")
		}
		first, last, total, ok := parseContentRange(header)
		if !ok || first != offset {
			return broken("server answered with the wrong range")
		}
		n, err := storage.CheckRange(key, total, offset, length)
		if err != nil {
			return nil, err
		}
		if last != offset+n-1 || (size >= 0 && size != n) {
			return broken("server answered with the wrong range")
		}
		want = n
	}
	if want > maxPut {
		return broken("object of %d bytes is implausibly large", want)
	}

	timer := time.AfterFunc(b.stall, func() { cancel(errStalled) })
	defer timer.Stop()
	src := readerFunc(func(p []byte) (int, error) {
		n, err := rc.Read(p)
		if n > 0 {
			timer.Reset(b.stall)
		}
		return n, err
	})
	// Do not trust the announced size with a huge allocation up front.
	buf := bytes.NewBuffer(make([]byte, 0, min(want, 128<<20)+bytes.MinRead))
	got, err := io.CopyN(buf, src, want)
	if err == nil {
		// Reading to the end also detects extra data and lets the
		// connection be reused.
		var extra int64
		extra, err = io.Copy(io.Discard, io.LimitReader(src, 1))
		if extra != 0 {
			return broken("server sent more than %d bytes", want)
		}
	}
	if err != nil {
		if context.Cause(wctx) == errStalled {
			err = errStalled
		} else if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, b.fail(ctx, "get", key, fmt.Errorf("after %d of %d bytes: %w", got, want, err))
	}
	return buf.Bytes(), nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Stat uses a one-byte GET, not HEAD: an error answer to HEAD has no body, so
// a missing bucket would be indistinguishable from a missing object.
func (b *backend) Stat(ctx context.Context, key string) (storage.Info, error) {
	name, err := b.object(key)
	if err != nil {
		return storage.Info{}, err
	}
	rc, obj, h, err := b.getObject(ctx, name, "bytes=0-0")
	if err != nil {
		if !isBadRange(err) {
			return storage.Info{}, b.fail(ctx, "stat", key, err)
		}
		// The object exists but is empty.
		obj, err = b.client.StatObject(ctx, b.bucket, name, minio.StatObjectOptions{})
		if err != nil {
			return storage.Info{}, b.fail(ctx, "stat", key, err)
		}
		return storage.Info{Key: key, Size: obj.Size, ModTime: obj.LastModified}, nil
	}
	defer rc.Close()
	var size int64
	if header := h.Get("Content-Range"); header != "" {
		_, _, total, ok := parseContentRange(header)
		if !ok {
			return storage.Info{}, fmt.Errorf("s3: stat %s: server sent a malformed Content-Range", key)
		}
		size = total
		io.Copy(io.Discard, io.LimitReader(rc, 2))
	} else if size = contentLength(h); size < 0 {
		return storage.Info{}, fmt.Errorf("s3: stat %s: server did not say how large the object is", key)
	}
	return storage.Info{Key: key, Size: size, ModTime: obj.LastModified}, nil
}

// remove is the plain DELETE.
func (b *backend) remove(ctx context.Context, key, name string) error {
	err := b.client.RemoveObject(ctx, b.bucket, name, minio.RemoveObjectOptions{})
	if err == nil {
		return ctx.Err()
	}
	e := minio.ToErrorResponse(err)
	// The client expects 204; some servers answer 200.
	if e.StatusCode == http.StatusOK || e.StatusCode == http.StatusAccepted {
		return nil
	}
	if err := b.fail(ctx, "delete", key, err); !errors.Is(err, storage.ErrNotExist) {
		return err
	}
	return nil
}

func (b *backend) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	var fnErr error
	err := b.list(ctx, prefix, 0, func(i storage.Info) error {
		fnErr = fn(i)
		return fnErr
	})
	if fnErr != nil {
		return fnErr
	}
	if err != nil {
		return b.fail(ctx, "list", prefix, err)
	}
	return nil
}

// list returns the client's own errors, unclassified.
func (b *backend) list(ctx context.Context, prefix string, pageSize int, fn func(storage.Info) error) error {
	full := b.prefix + prefix
	owner := false
	for _, v1 := range []bool{false, true} {
		first := ""
		seen := 0
		fallback := false
		for obj := range b.client.ListObjectsIter(ctx, b.bucket, minio.ListObjectsOptions{
			Prefix: full, Recursive: true, MaxKeys: pageSize, FetchOwner: &owner, UseV1: v1,
		}) {
			if obj.Err != nil {
				// Also how a server that only knows V1 shows up.
				if !v1 && seen == 0 && minio.ToErrorResponse(obj.Err).Code == "NotImplemented" {
					fallback = true
					break
				}
				return obj.Err
			}
			if !strings.HasPrefix(obj.Key, full) {
				return errors.New("server listed an object outside the requested prefix")
			}
			if obj.Key == first {
				return errors.New("server repeats itself while listing; the listing would never end")
			}
			if seen == 0 {
				first = obj.Key
			}
			seen++
			key := strings.TrimPrefix(obj.Key, b.prefix)
			if key == "" || strings.HasSuffix(key, "/") {
				continue // "folder" placeholders made by web consoles
			}
			if err := fn(storage.Info{Key: key, Size: obj.Size, ModTime: obj.LastModified}); err != nil {
				return err
			}
		}
		if !fallback {
			break
		}
	}
	// The iterator ends silently when the context is cancelled.
	return ctx.Err()
}
