//go:build !windows && !linux && !darwin

package app

import "errors"

type noAutostart struct{}

func systemAutostart() autostarter { return noAutostart{} }

func (noAutostart) Enabled() (bool, error) { return false, nil }

func (noAutostart) Set(enabled bool, exe, home string) error {
	if !enabled {
		return nil
	}
	return errors.New("starting at login is not supported on this system")
}
