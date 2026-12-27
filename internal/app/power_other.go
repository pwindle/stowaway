//go:build !windows && !linux

package app

// onACPower assumes mains power where there is no cheap way to ask.
func onACPower() bool { return true }
