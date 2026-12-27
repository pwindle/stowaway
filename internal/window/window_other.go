//go:build !windows

package window

func show(Options) error { return ErrMissing }

// Close closes the window of home.
func Close(home string) {}

// CloseFrom closes the windows of the programs in dir.
func CloseFrom(dir string) {}
