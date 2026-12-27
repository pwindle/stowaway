package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"stowaway/internal/crypto"
)

// WritePrivate replaces a file that only the current user can read.
func WritePrivate(path string, data []byte) error { return writeFileAtomic(path, data) }

// writeFileAtomic replaces path with data: temporary file, fsync, rename. The
// file is only readable by the current user.
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := CreatePrivate(filepath.Join(dir, filepath.Base(path)+".tmp-"+crypto.RandomHex(8)))
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	// Windows refuses to replace a file that a virus scanner or another reader
	// has open for a moment.
	for i := 0; ; i++ {
		if err = os.Rename(f.Name(), path); err == nil || i >= 20 {
			break
		}
		time.Sleep(time.Duration(i+1) * 5 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	if d, e := os.Open(dir); e == nil {
		d.Sync() // not supported everywhere
		d.Close()
	}
	return nil
}

// sweepTemps removes what writeFileAtomic left when the program was killed.
// Nobody takes an hour to write such a small file.
func sweepTemps(dir string) {
	names, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
	for _, name := range names {
		_, random, _ := strings.Cut(filepath.Base(name), ".tmp-")
		if fi, err := os.Lstat(name); err == nil && fi.Mode().IsRegular() && len(random) == 16 && time.Since(fi.ModTime()) > time.Hour {
			os.Remove(name)
		}
	}
}

// readFile is os.ReadFile, retried while another process is replacing the file.
func readFile(path string) (b []byte, err error) {
	for i := 0; ; i++ {
		b, err = os.ReadFile(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) || i >= 20 {
			return b, err
		}
		time.Sleep(time.Duration(i+1) * 5 * time.Millisecond)
	}
}

// readJSON fills v from path. A missing file leaves v untouched.
func readJSON(path string, v any) error {
	b, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s is damaged: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

// errLocked means another process (or another App) holds a lock file.
var errLocked = errors.New("locked")

// fileLock is an operating system lock on a file. The system releases it when
// its owner dies, so a crash can never leave it held.
type fileLock struct{ f *os.File }

func tryLock(path string) (*fileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &fileLock{f}, nil
}

// waitLock is for the short locks around read-modify-write of state files.
func waitLock(ctx context.Context, path string) (*fileLock, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		l, err := tryLock(path)
		if !errors.Is(err, errLocked) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for %s: %w", path, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (l *fileLock) unlock() {
	if l != nil {
		unlockFile(l.f)
		l.f.Close()
	}
}
