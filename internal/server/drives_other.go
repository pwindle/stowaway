//go:build !windows

package server

// driveRoots reports that this system has no drive letters.
func driveRoots() ([]string, bool) { return nil, false }
