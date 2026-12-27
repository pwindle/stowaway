// Package localstore stores objects in a folder: an internal disk, an external
// drive or a mounted network share.
//
// The folder carries a marker file. While the backend is open the marker must
// stay there; if it disappears (the drive was unplugged or the share dropped,
// leaving an empty mount point) every operation fails instead of reporting an
// empty destination or filling up the system disk.
package localstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"stowaway/internal/storage"
)

const (
	// marker identifies a destination folder that has been used before.
	marker = ".stowaway-destination"
	// tmpPrefix starts temporary file names. '~' is not allowed in keys, so
	// they can never be mistaken for objects.
	tmpPrefix = "~tmp-"
	// reservedPrefix escapes key segments that Windows would treat as devices.
	reservedPrefix = "~r"
	// dotSuffix escapes a trailing dot, which Windows silently drops.
	dotSuffix = "~d"

	staleAge  = 24 * time.Hour
	chunkSize = 1 << 20
)

func init() {
	storage.Register(storage.Type{
		Name:  "local",
		Title: "Folder, external drive or NAS",
		Help:  "Stores backups in a folder on this computer, a plugged-in drive or a mounted network share.",
		Fields: []storage.Field{
			{Key: "path", Label: "Folder", Help: "The folder to store backups in. Its parent folder must already exist.", Required: true},
		},
		Open: open,
	})
}

type store struct {
	root string
}

func open(ctx context.Context, cfg storage.Config) (storage.Backend, error) {
	p := cfg.Get("path")
	if p == "" {
		return nil, storage.Permanent(errors.New("local: path is required"))
	}
	root, err := filepath.Abs(p)
	if err != nil {
		return nil, storage.Permanent(fmt.Errorf("local: %w", err))
	}
	expect := false
	if v := cfg.Get("expect_existing"); v != "" {
		if expect, err = strconv.ParseBool(v); err != nil {
			return nil, storage.Permanent(fmt.Errorf("local: expect_existing must be true or false, not %q", v))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	fi, err := os.Stat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if expect {
			return nil, storage.Permanent(fmt.Errorf("local: %s does not exist (drive not mounted?)", root))
		}
		parent := filepath.Dir(root)
		if pi, err := os.Stat(parent); err != nil || !pi.IsDir() {
			return nil, storage.Permanent(fmt.Errorf("local: parent folder %s does not exist (is the drive plugged in and the share mounted?)", parent))
		}
		// Only the last element is ever created.
		if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, classify(fmt.Errorf("local: %w", err))
		}
		syncDir(parent)
	case err != nil:
		return nil, fmt.Errorf("local: %w", err)
	case !fi.IsDir():
		return nil, storage.Permanent(fmt.Errorf("local: %s is not a folder", root))
	}

	s := &store{root: root}
	mp := filepath.Join(root, marker)
	if _, err := os.Stat(mp); errors.Is(err, fs.ErrNotExist) {
		if expect {
			return nil, storage.Permanent(fmt.Errorf("local: %s has no %s file (drive not mounted?)", root, marker))
		}
		if err := s.writeAtomic(ctx, mp, []byte("This folder holds Stowaway backups. Do not delete this file.\n")); err != nil {
			return nil, classify(fmt.Errorf("local: cannot write to %s: %w", root, err))
		}
	} else if err != nil {
		return nil, fmt.Errorf("local: %w", err)
	}
	s.cleanStale(ctx)
	return s, nil
}

// cleanStale removes temporary files left behind by interrupted writes. It is
// best effort: errors only mean the files stay, invisible, until next time.
func (s *store) cleanStale(ctx context.Context) {
	cutoff := time.Now().Add(-staleAge)
	_ = filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != s.root && !storage.ValidKey(decode(d.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), tmpPrefix) {
			if fi, err := d.Info(); err == nil && fi.ModTime().Before(cutoff) {
				_ = os.Remove(p)
			}
		}
		return nil
	})
}

var reserved = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true}

func isReserved(seg string) bool {
	base, _, _ := strings.Cut(seg, ".")
	if reserved[base] {
		return true
	}
	return len(base) == 4 && (base[:3] == "com" || base[:3] == "lpt") && base[3] >= '0' && base[3] <= '9'
}

// encode turns a key segment into a file name that every filesystem keeps
// as is. It is applied on all systems so that a drive can move between them.
func encode(seg string) string {
	if strings.HasSuffix(seg, ".") {
		seg = seg[:len(seg)-1] + dotSuffix
	}
	if isReserved(seg) {
		seg = reservedPrefix + seg
	}
	return seg
}

// decode reverses encode. Names that encode would not produce come back as
// something that is not a valid key.
func decode(name string) string {
	seg := strings.TrimPrefix(name, reservedPrefix)
	if s, ok := strings.CutSuffix(seg, dotSuffix); ok {
		seg = s + "."
	}
	if encode(seg) != name {
		return "~"
	}
	return seg
}

func (s *store) file(key string) (string, error) {
	if !storage.ValidKey(key) || key == marker {
		return "", storage.Permanent(fmt.Errorf("local: invalid key %q", key))
	}
	p := s.root
	for _, seg := range strings.Split(key, "/") {
		p = filepath.Join(p, encode(seg))
	}
	return p, nil
}

// mounted checks that the destination is still there.
func (s *store) mounted() error {
	_, err := os.Stat(filepath.Join(s.root, marker))
	if errors.Is(err, fs.ErrNotExist) {
		return storage.Permanent(fmt.Errorf("local: %s is gone (drive not mounted?)", s.root))
	}
	if err != nil {
		return fmt.Errorf("local: %w", err)
	}
	return nil
}

// missing turns "file not found" into ErrNotExist, but only if the
// destination itself is still present.
func (s *store) missing(key string) error {
	if err := s.mounted(); err != nil {
		return err
	}
	if p, err := s.file(key); err == nil {
		if err := s.dangling(p); err != nil {
			return err
		}
	}
	return fmt.Errorf("local: %s: %w", key, storage.ErrNotExist)
}

func isLink(m fs.FileMode) bool { return m&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

// dangling reports a link or junction between p and the root that leads
// nowhere, typically to a drive that is not mounted: what lies behind it is
// unreachable, not gone.
func (s *store) dangling(p string) error {
	for ; len(p) > len(s.root); p = filepath.Dir(p) {
		if li, err := os.Lstat(p); err == nil && isLink(li.Mode()) {
			if _, err := os.Stat(p); err != nil {
				// Not wrapped: this must not read as a missing object.
				return fmt.Errorf("local: %s is a link that cannot be followed (drive not mounted?): %v", p, err)
			}
		}
	}
	return nil
}

// walk calls fn for the objects below dir, whose key is rel ("" or ending in a
// slash). Unlike filepath.WalkDir it follows links and junctions, which people
// use to put the folder, or part of it, on another disk. above holds the
// folders being walked, to stop at a link that leads back up.
func (s *store) walk(ctx context.Context, dir, rel, prefix string, above []fs.FileInfo, fn func(storage.Info) error) error {
	self, err := os.Stat(dir)
	if err != nil {
		return err
	}
	for _, a := range above {
		if os.SameFile(a, self) {
			return nil
		}
	}
	above = append(above, self)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, d := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := rel + decode(d.Name())
		p := filepath.Join(dir, d.Name())
		// Foreign names (temporary files, recycle bins) are not looked at.
		sub := key + "/"
		below := strings.HasPrefix(sub, prefix) || strings.HasPrefix(prefix, sub)
		if !storage.ValidKey(key) || key == marker || !(below || strings.HasPrefix(key, prefix)) {
			continue
		}
		fi, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			if err := s.dangling(p); err != nil {
				return err
			}
			continue // deleted while we were listing
		}
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			if below {
				if err := s.walk(ctx, p, sub, prefix, above, fn); err != nil {
					return err
				}
			}
		case strings.HasPrefix(key, prefix):
			if err := fn(storage.Info{Key: key, Size: fi.Size(), ModTime: fi.ModTime()}); err != nil {
				return err
			}
		}
	}
	return nil
}

// mkdirs creates the folders between the root and dir. It never creates the
// root itself.
func (s *store) mkdirs(dir string) error {
	if dir == s.root {
		return nil
	}
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return nil
	}
	parent := filepath.Dir(dir)
	if err := s.mkdirs(parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	syncDir(parent)
	return nil
}

func (s *store) Put(ctx context.Context, key string, data []byte) error {
	p, err := s.file(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.mounted(); err != nil {
		return err
	}
	if err := s.mkdirs(filepath.Dir(p)); err != nil {
		return classify(fmt.Errorf("local: put %s: %w", key, err))
	}
	if err := s.writeAtomic(ctx, p, data); err != nil {
		return classify(fmt.Errorf("local: put %s: %w", key, err))
	}
	return nil
}

// writeAtomic writes data next to p, flushes it to disk and renames it into
// place.
func (s *store) writeAtomic(ctx context.Context, p string, data []byte) (err error) {
	var rnd [12]byte
	rand.Read(rnd[:])
	dir := filepath.Dir(p)
	tmp := filepath.Join(dir, tmpPrefix+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
		if err != nil {
			os.Remove(tmp)
		}
	}()
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := f.Write(data[:min(len(data), chunkSize)])
		if err != nil {
			return err
		}
		data = data[n:]
	}
	if err := f.Sync(); err != nil {
		return err
	}
	closed = true
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := retryBusy(ctx, func() error { return os.Rename(tmp, p) }); err != nil {
		return err
	}
	return syncDir(dir)
}

// retryBusy retries fn while Windows reports the file as in use, which virus
// scanners, indexers and concurrent readers cause for short moments.
func retryBusy(ctx context.Context, fn func() error) error {
	delay := 5 * time.Millisecond
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || !busy(err) || attempt >= 12 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 500*time.Millisecond)
	}
}

func busy(err error) bool {
	var errno syscall.Errno
	if runtime.GOOS != "windows" || !errors.As(err, &errno) {
		return false
	}
	// Access denied, sharing violation, lock violation.
	return errno == 5 || errno == 32 || errno == 33
}

// syncDir makes a rename or a new folder durable. Windows cannot sync folders,
// and some network filesystems refuse to; neither is an error.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	err = f.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
}

// classify marks errors that retrying cannot fix.
func classify(err error) error {
	if err == nil {
		return nil
	}
	full := errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.EROFS)
	var errno syscall.Errno
	if runtime.GOOS == "windows" && errors.As(err, &errno) {
		// Handle disk full, disk full, write protected.
		full = full || errno == 39 || errno == 112 || errno == 19
	}
	if full {
		return storage.Permanent(err)
	}
	return err
}

func (s *store) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	p, err := s.file(key)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var f *os.File
	err = retryBusy(ctx, func() (e error) {
		f, e = os.Open(p)
		return e
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, s.missing(key)
	}
	if err != nil {
		return nil, fmt.Errorf("local: get %s: %w", key, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("local: get %s: %w", key, err)
	}
	if fi.IsDir() {
		return nil, s.missing(key)
	}
	n, err := storage.CheckRange(key, fi.Size(), offset, length)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	r := io.NewSectionReader(f, offset, n)
	for done := 0; done < len(out); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(done+chunkSize, len(out))
		if _, err := io.ReadFull(r, out[done:end]); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("local: get %s: %w", key, err)
		}
		done = end
	}
	return out, nil
}

func (s *store) Stat(ctx context.Context, key string) (storage.Info, error) {
	p, err := s.file(key)
	if err != nil {
		return storage.Info{}, err
	}
	if err := ctx.Err(); err != nil {
		return storage.Info{}, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && fi.IsDir()) {
		return storage.Info{}, s.missing(key)
	}
	if err != nil {
		return storage.Info{}, fmt.Errorf("local: stat %s: %w", key, err)
	}
	return storage.Info{Key: key, Size: fi.Size(), ModTime: fi.ModTime()}, nil
}

func (s *store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.mounted(); err != nil {
		return err
	}
	start, rel := s.root, ""
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		dir := prefix[:i]
		if !storage.ValidKey(dir) {
			return nil
		}
		for _, seg := range strings.Split(dir, "/") {
			start = filepath.Join(start, encode(seg))
		}
		rel = dir + "/"
	}
	// A missing start folder just means that nothing matches.
	fi, err := os.Stat(start)
	if errors.Is(err, fs.ErrNotExist) {
		if err := s.dangling(start); err != nil {
			return err
		}
		return s.mounted()
	}
	if err != nil {
		return fmt.Errorf("local: list %q: %w", prefix, err)
	}
	if !fi.IsDir() {
		return s.mounted()
	}
	var fnErr error
	err = s.walk(ctx, start, rel, prefix, nil, func(i storage.Info) error {
		fnErr = fn(i)
		return fnErr
	})
	if fnErr != nil {
		return fnErr
	}
	if err != nil {
		return fmt.Errorf("local: list %q: %w", prefix, err)
	}
	// If the drive vanished during the walk, what we saw may be incomplete.
	return s.mounted()
}

func (s *store) Delete(ctx context.Context, key string) error {
	p, err := s.file(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && fi.IsDir()) {
		return s.mounted()
	}
	if err != nil {
		return fmt.Errorf("local: delete %s: %w", key, err)
	}
	err = retryBusy(ctx, func() error { return os.Remove(p) })
	if errors.Is(err, fs.ErrNotExist) {
		return s.mounted()
	}
	if err != nil {
		return classify(fmt.Errorf("local: delete %s: %w", key, err))
	}
	return syncDir(filepath.Dir(p))
}

func (s *store) Location() string { return s.root }

func (s *store) Close() error { return nil }
