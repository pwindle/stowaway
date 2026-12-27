package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// launchAgent is a plist in ~/Library/LaunchAgents, read by launchd at login.
type launchAgent struct{}

func systemAutostart() autostarter { return launchAgent{} }

func (launchAgent) path() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", "io.stowaway.agent.plist"), err
}

func (l launchAgent) Enabled() (bool, error) {
	p, err := l.path()
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (l launchAgent) Set(enabled bool, exe, home string) error {
	p, err := l.path()
	if err != nil {
		return err
	}
	if !enabled {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	plist, err := launchdPlist(exe, home)
	if err != nil {
		return err
	}
	return writeFileAtomic(p, plist)
}
