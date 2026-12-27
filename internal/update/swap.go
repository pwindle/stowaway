package update

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// A new file waits as "name.new.exe", and the one it replaced stays as
// "name.old.exe" until the new version has proven that it starts. Windows lets
// a program that is running be renamed, but not overwritten.

func variant(name, what string) string {
	ext := filepath.Ext(name)
	return strings.TrimSuffix(name, ext) + "." + what + ext
}

func stagedName(name string) string { return variant(name, "new") }
func oldName(name string) string    { return variant(name, "old") }

// Stage writes a file that has to be complete before anything relies on it.
func Stage(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// Staged is where Download and the installer put a file before Swap.
func Staged(dir, name string) string { return filepath.Join(dir, stagedName(name)) }

// Swap puts the staged files in place of the current ones. If one cannot be
// replaced, all are put back.
func Swap(dir string, names []string) error {
	for i, name := range names {
		if err := swapOne(dir, name); err != nil {
			return errors.Join(err, Undo(dir, names[:i]))
		}
	}
	return nil
}

func swapOne(dir, name string) error {
	cur, staged, old := filepath.Join(dir, name), filepath.Join(dir, stagedName(name)), filepath.Join(dir, oldName(name))
	if _, err := os.Stat(staged); err != nil {
		return err
	}
	if err := os.Remove(old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err // it is still running
	}
	err := os.Rename(cur, old)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Between these two the program is missing. If the computer dies right now,
	// the launcher puts the old one back, see Recover.
	if rerr := os.Rename(staged, cur); rerr != nil {
		if err == nil {
			rerr = errors.Join(rerr, os.Rename(old, cur))
		}
		return rerr
	}
	return nil
}

// Undo brings the replaced files back.
func Undo(dir string, names []string) error {
	var errs []error
	for _, name := range names {
		cur, old := filepath.Join(dir, name), filepath.Join(dir, oldName(name))
		if _, err := os.Stat(old); errors.Is(err, fs.ErrNotExist) {
			continue // there was none before
		}
		bad := filepath.Join(dir, stagedName(name))
		os.Remove(bad)
		if err := os.Rename(cur, bad); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, os.Rename(old, cur))
		os.Remove(bad) // fails while it still runs; Tidy gets it later
	}
	return errors.Join(errs...)
}

// Recover makes sure that name exists, after an interrupted Swap.
func Recover(dir, name string) {
	cur := filepath.Join(dir, name)
	if _, err := os.Stat(cur); errors.Is(err, fs.ErrNotExist) {
		os.Rename(filepath.Join(dir, oldName(name)), cur)
	}
}

// Tidy removes what earlier updates left. It must not run during one.
func Tidy(dir string) {
	for _, name := range []string{Program, Launcher} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			os.Remove(filepath.Join(dir, oldName(name)))
			os.Remove(filepath.Join(dir, stagedName(name)))
		}
	}
}
