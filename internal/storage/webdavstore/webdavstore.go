// Package webdavstore stores objects on a WebDAV server.
package webdavstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"stowaway/internal/storage"
)

const (
	// tmpPrefix starts temporary file names. '~' is not allowed in keys.
	tmpPrefix = "~tmp-"
	staleAge  = 24 * time.Hour
)

func init() {
	storage.Register(storage.Type{
		Name:  "webdav",
		Title: "WebDAV (Nextcloud, Koofr, pCloud, ...)",
		Help:  "Stores backups in a folder of any WebDAV service.",
		Fields: []storage.Field{
			{Key: "url", Label: "Folder address", Help: "For Nextcloud: https://host/remote.php/dav/files/USER/stowaway", Required: true},
			{Key: "user", Label: "User name"},
			{Key: "password", Label: "Password", Help: "Use an app password if the service offers one.", Secret: true},
		},
		Open: open,
	})
}

type store struct {
	base           *url.URL // ends in a slash, carries no credentials or query
	user, password string
	client         *http.Client

	dirs   sync.Map    // collections known to exist, by key
	noMove atomic.Bool // the server cannot MOVE
	// sawConfig is set once the object "config" is known to be stored. While
	// it is, a folder without it is an outage, not an empty destination.
	sawConfig atomic.Bool
}

func open(ctx context.Context, cfg storage.Config) (storage.Backend, error) {
	bad := func(msg string) (storage.Backend, error) {
		return nil, storage.Permanent(errors.New("webdav: " + msg))
	}
	// Parse errors quote the input, which may hold a password, so they are
	// not passed on.
	u, err := url.Parse(strings.TrimSpace(cfg.Get("url")))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return bad("url must look like https://server/folder")
	}
	s := &store{user: cfg.Get("user"), password: cfg.Get("password"), client: newClient()}
	if u.User != nil {
		if s.user == "" {
			s.user = u.User.Username()
		}
		if s.password == "" {
			s.password, _ = u.User.Password()
		}
		u.User = nil
	}
	allowHTTP := cfg.Get("allow_http")
	q := u.Query()
	if v := q.Get("allow_http"); v != "" {
		allowHTTP = v
		q.Del("allow_http")
	}
	if len(q) > 0 {
		return bad("url must not contain a query string")
	}
	u.RawQuery, u.Fragment, u.ForceQuery = "", "", false
	if ok, _ := strconv.ParseBool(allowHTTP); u.Scheme == "http" && !ok && !isLoopback(u.Hostname()) {
		return bad("refusing plain http, which sends the password unprotected; use https, or set allow_http=true")
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
		if u.RawPath != "" {
			u.RawPath += "/"
		}
	}
	s.base = u

	// Fail fast, creating the last folder of the address if needed.
	entries, err := s.propfind(ctx, u, "0", "the folder")
	if errors.Is(err, errMissing) {
		if expect, _ := strconv.ParseBool(cfg.Get("expect_existing")); expect {
			return bad("there is no folder " + s.Location())
		}
		res, err := s.do(ctx, "MKCOL", u, nil, nil)
		if err != nil {
			return nil, err
		}
		drain(res)
		switch res.StatusCode {
		case http.StatusCreated, http.StatusMethodNotAllowed:
		case http.StatusNotFound, http.StatusConflict:
			return bad("the parent of " + s.Location() + " does not exist; check the url")
		default:
			return nil, statusError("create", "the folder", res.StatusCode)
		}
	} else if err != nil {
		return nil, err
	} else if !entries[0].dir {
		return bad(s.Location() + " is not a folder")
	}
	return s, nil
}

// url returns the address of a key or, with a trailing slash, of a folder.
// Keys hold no characters that need escaping and no dot segments.
func (s *store) url(rel string) *url.URL {
	u := *s.base
	if u.RawPath != "" {
		u.RawPath += rel
	}
	u.Path += rel
	return &u
}

func checkKey(key string) error {
	if !storage.ValidKey(key) {
		return storage.Permanent(fmt.Errorf("webdav: invalid key %q", key))
	}
	return nil
}

func missing(key string) error {
	return fmt.Errorf("webdav: %s: %w", key, storage.ErrNotExist)
}

func (s *store) saw(key string) {
	if key == "config" {
		s.sawConfig.Store(true)
	}
}

// absent is asked when something seems not to exist. It returns an error if
// that cannot be believed because the destination itself is not there: a moved
// folder, a wrong address or an unmounted drive behind the server. The error
// must not read as storage.ErrNotExist.
func (s *store) absent(ctx context.Context) error {
	if _, err := s.propfind(ctx, s.base, "0", "the folder"); err != nil {
		return fmt.Errorf("webdav: %s is not reachable: %w", s.Location(), err)
	}
	if s.sawConfig.Load() {
		if _, err := s.propfind(ctx, s.url("config"), "0", "config"); err != nil {
			return fmt.Errorf("webdav: %s no longer holds its config: %w", s.Location(), err)
		}
	}
	return nil
}

// mkdirs creates the collections leading to dir ("" is the root).
func (s *store) mkdirs(ctx context.Context, dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	if _, ok := s.dirs.Load(dir); ok {
		return nil
	}
	if err := s.mkdirs(ctx, path.Dir(dir)); err != nil {
		return err
	}
	u := s.url(dir + "/")
	res, err := s.do(ctx, "MKCOL", u, nil, nil)
	if err != nil {
		return err
	}
	drain(res)
	// 405 means it exists already.
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusMethodNotAllowed {
		// Some servers answer differently when a concurrent Put won the race.
		entries, err := s.propfind(ctx, u, "0", dir)
		if err != nil || !entries[0].dir {
			return statusError("create folder", dir, res.StatusCode)
		}
	}
	s.dirs.Store(dir, true)
	return nil
}

func (s *store) upload(ctx context.Context, rel, key string, data []byte) (int, error) {
	if data == nil {
		data = []byte{}
	}
	res, err := s.do(ctx, http.MethodPut, s.url(rel), map[string]string{"Content-Type": "application/octet-stream"}, data)
	if err != nil {
		return 0, err
	}
	drain(res)
	switch res.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return res.StatusCode, nil
	}
	return res.StatusCode, statusError("put", key, res.StatusCode)
}

// remove deletes a leftover, even if the caller's context is already done.
func (s *store) remove(ctx context.Context, rel string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if res, err := s.do(ctx, http.MethodDelete, s.url(rel), nil, nil); err == nil {
		drain(res)
	}
}

// parentGone reports statuses that servers use for a missing collection.
func parentGone(code int) bool {
	return code == http.StatusNotFound || code == http.StatusConflict
}

func (s *store) Put(ctx context.Context, key string, data []byte) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		code, err := s.put(ctx, key, data)
		if err == nil {
			s.saw(key)
		}
		if err == nil || attempt > 0 || !parentGone(code) {
			return err
		}
		s.dirs.Clear() // a folder was removed behind our back
	}
}

func (s *store) put(ctx context.Context, key string, data []byte) (int, error) {
	dir := path.Dir(key)
	if err := s.mkdirs(ctx, dir); err != nil {
		return 0, err
	}
	if s.noMove.Load() {
		return s.putDirect(ctx, key, data)
	}
	var rnd [12]byte
	rand.Read(rnd[:])
	tmp := path.Join(dir, tmpPrefix+hex.EncodeToString(rnd[:]))
	moved := false
	defer func() {
		if !moved {
			s.remove(ctx, tmp)
		}
	}()
	if code, err := s.upload(ctx, tmp, key, data); err != nil {
		return code, err
	}
	res, err := s.do(ctx, "MOVE", s.url(tmp), map[string]string{
		"Destination": s.url(key).String(),
		"Overwrite":   "T",
	}, nil)
	if err != nil {
		return 0, err
	}
	drain(res)
	switch res.StatusCode {
	case http.StatusCreated, http.StatusNoContent, http.StatusOK:
		moved = true
		return res.StatusCode, nil
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		s.noMove.Store(true)
		return s.putDirect(ctx, key, data)
	}
	return res.StatusCode, statusError("put (move)", key, res.StatusCode)
}

// putDirect is for servers without MOVE. The size check catches truncation.
func (s *store) putDirect(ctx context.Context, key string, data []byte) (int, error) {
	code, err := s.upload(ctx, key, key, data)
	if err != nil {
		// Do not leave a partial object. An intact old one may be lost with
		// it, which the contract allows; a truncated one it does not.
		// An object of the right size is left alone: it is the old, intact
		// one, or the server refused the request without touching it.
		if code == 0 {
			s.remove(ctx, key)
		} else if info, serr := s.Stat(ctx, key); serr == nil && info.Size != int64(len(data)) &&
			code != http.StatusUnauthorized && code != http.StatusForbidden {
			s.remove(ctx, key)
		}
		return code, err
	}
	info, err := s.Stat(ctx, key)
	if err == nil && info.Size != int64(len(data)) {
		err = fmt.Errorf("webdav: put %s: server stored %d of %d bytes", key, info.Size, len(data))
	}
	if err != nil {
		s.remove(ctx, key)
		return 0, err
	}
	return code, nil
}

func (s *store) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Ranges that HTTP cannot express are answered from the object's size.
	if offset < 0 || length == 0 {
		info, err := s.Stat(ctx, key)
		if err != nil {
			return nil, err
		}
		if _, err := storage.CheckRange(key, info.Size, offset, length); err != nil {
			return nil, err
		}
		return []byte{}, nil
	}
	rng := ""
	switch {
	case length > 0 && offset+length > 0: // no overflow
		rng = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	case length < 0 && offset > 0:
		rng = fmt.Sprintf("bytes=%d-", offset)
	}
	out, err := s.get(ctx, key, offset, length, rng)
	if errors.Is(err, errBadRange) {
		// The server's partial answer cannot be used: take the whole object.
		out, err = s.get(ctx, key, offset, length, "")
	}
	if err == nil {
		s.saw(key)
	}
	return out, err
}

var errBadRange = errors.New("server returned a different range from the one asked for")

func (s *store) get(ctx context.Context, key string, offset, length int64, rng string) ([]byte, error) {
	header := map[string]string{}
	if rng != "" {
		header["Range"] = rng
	}
	res, err := s.do(ctx, http.MethodGet, s.url(key), header, nil)
	if err != nil {
		return nil, err
	}
	defer drain(res)
	read := func() ([]byte, error) {
		b, err := io.ReadAll(res.Body)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("webdav: get %s: %w", key, err)
		}
		return b, nil
	}
	switch res.StatusCode {
	case http.StatusOK:
		body, err := read()
		if err != nil {
			return nil, err
		}
		// Without a declared length or chunking, a cut connection looks like
		// the end of the file.
		if res.ContentLength < 0 && len(res.TransferEncoding) == 0 && res.ProtoMajor == 1 {
			info, err := s.Stat(ctx, key)
			if err != nil {
				return nil, err
			}
			if info.Size != int64(len(body)) {
				return nil, fmt.Errorf("webdav: get %s: received %d of %d bytes", key, len(body), info.Size)
			}
		}
		n, err := storage.CheckRange(key, int64(len(body)), offset, length)
		if err != nil {
			return nil, err
		}
		if n == int64(len(body)) {
			return body, nil
		}
		return append([]byte{}, body[offset:offset+n]...), nil

	case http.StatusPartialContent:
		var start, end, total int64
		if rng == "" {
			return nil, fmt.Errorf("webdav: get %s: unasked partial answer", key)
		}
		if _, err := fmt.Sscanf(res.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil ||
			start != offset || end < start || end >= total {
			return nil, errBadRange
		}
		n, err := storage.CheckRange(key, total, offset, length)
		if err != nil {
			return nil, err
		}
		if end-start+1 != n {
			return nil, errBadRange
		}
		body, err := read()
		if err != nil {
			return nil, err
		}
		if int64(len(body)) != n {
			return nil, fmt.Errorf("webdav: get %s: received %d of %d bytes", key, len(body), n)
		}
		return body, nil

	case http.StatusRequestedRangeNotSatisfiable:
		info, err := s.Stat(ctx, key)
		if err != nil {
			return nil, err
		}
		if _, err := storage.CheckRange(key, info.Size, offset, length); err != nil {
			return nil, err
		}
		return nil, errBadRange

	case http.StatusNotFound, http.StatusConflict:
		if err := s.absent(ctx); err != nil {
			return nil, err
		}
		return nil, missing(key)
	}
	return nil, statusError("get", key, res.StatusCode)
}

func (s *store) Stat(ctx context.Context, key string) (storage.Info, error) {
	if err := checkKey(key); err != nil {
		return storage.Info{}, err
	}
	entries, err := s.propfind(ctx, s.url(key), "0", key)
	if errors.Is(err, errMissing) {
		if err := s.absent(ctx); err != nil {
			return storage.Info{}, err
		}
		return storage.Info{}, missing(key)
	}
	if err != nil {
		return storage.Info{}, err
	}
	e := entries[0]
	if e.dir {
		return storage.Info{}, missing(key)
	}
	if e.size < 0 {
		return storage.Info{}, fmt.Errorf("webdav: stat %s: server did not report a size", key)
	}
	s.saw(key)
	return storage.Info{Key: key, Size: e.size, ModTime: e.modTime}, nil
}

// List walks the folders one level at a time, since many servers refuse an
// infinite depth.
func (s *store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	start := ""
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		if !storage.ValidKey(prefix[:i]) {
			return nil
		}
		start = prefix[:i+1]
	}
	found := 0
	var walk func(rel string) error // rel is "" or ends in a slash
	walk = func(rel string) error {
		name := "folder /" + rel
		u := s.url(rel)
		entries, err := s.propfind(ctx, u, "1", name)
		if errors.Is(err, errMissing) && rel == start && rel != "" {
			return nil // List makes sure that the destination is there
		}
		if err != nil {
			return fmt.Errorf("webdav: list %s: %w", name, err)
		}
		if rel == start && rel != "" && len(entries) == 1 && !entries[0].dir {
			return nil // the prefix names a file
		}
		kids, err := children(entries, u.Path)
		if err != nil {
			return fmt.Errorf("webdav: list %s: %w", name, err)
		}
		for _, e := range kids {
			base := path.Base(e.path)
			key := rel + base
			if strings.HasPrefix(base, tmpPrefix) {
				if !e.dir && !e.modTime.IsZero() && time.Since(e.modTime) > staleAge {
					s.remove(ctx, key)
				}
				continue
			}
			if !storage.ValidKey(base) || !storage.ValidKey(key) {
				continue
			}
			if e.dir {
				if d := key + "/"; strings.HasPrefix(d, prefix) || strings.HasPrefix(prefix, d) {
					if err := walk(d); err != nil {
						return err
					}
				}
				continue
			}
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			if e.size < 0 {
				return fmt.Errorf("webdav: list: server did not report the size of %s", key)
			}
			found++
			s.saw(key)
			if err := fn(storage.Info{Key: key, Size: e.size, ModTime: e.modTime}); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(start); err != nil {
		return err
	}
	if found == 0 {
		return s.absent(ctx)
	}
	return nil
}

func (s *store) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if key == "config" {
		defer s.sawConfig.Store(false) // after the lookup below, which sets it
	}
	// DELETE on a collection removes everything in it, so look first.
	if _, err := s.Stat(ctx, key); errors.Is(err, storage.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	res, err := s.do(ctx, http.MethodDelete, s.url(key), nil, nil)
	if err != nil {
		return err
	}
	drain(res)
	switch res.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound:
		return nil
	}
	return statusError("delete", key, res.StatusCode)
}

func (s *store) Location() string { return strings.TrimSuffix(s.base.String(), "/") }

func (s *store) Close() error {
	s.client.CloseIdleConnections()
	return nil
}
