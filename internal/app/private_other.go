//go:build !windows

package app

import "os"

// CreatePrivate creates a new file that only the current user can read.
func CreatePrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

// MakePrivate takes an existing file away from other users.
func MakePrivate(path string) error { return os.Chmod(path, 0o600) }

func makePrivateDir(path string) error { return os.MkdirAll(path, 0o700) }
