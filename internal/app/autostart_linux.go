package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// systemdUser is a user unit, enabled by the same symlink "systemctl --user
// enable" would create, so no running systemd is needed to set it up.
type systemdUser struct{}

func systemAutostart() autostarter { return systemdUser{} }

func (systemdUser) paths() (unit, link string, err error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", "", err
	}
	base := filepath.Join(dir, "systemd", "user")
	return filepath.Join(base, "stowaway.service"), filepath.Join(base, "default.target.wants", "stowaway.service"), nil
}

func (s systemdUser) Enabled() (bool, error) {
	_, link, err := s.paths()
	if err != nil {
		return false, err
	}
	_, err = os.Lstat(link)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s systemdUser) Set(enabled bool, exe, home string) error {
	unit, link, err := s.paths()
	if err != nil {
		return err
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !enabled {
		if err := os.Remove(unit); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := writeFileAtomic(unit, systemdUnit(exe, home)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return err
	}
	return os.Symlink(unit, link)
}
