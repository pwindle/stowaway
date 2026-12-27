//go:build !windows

package install

// Refresh does nothing: only Windows has an installer.
func Refresh(string) error { return nil }
