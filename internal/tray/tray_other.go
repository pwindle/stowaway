//go:build !windows

package tray

import "context"

func run(context.Context, Options) error { return nil }

// Ask is only used with an icon.
func Ask(title, text, yes, no string) bool { return false }

// Tell is only used with an icon.
func Tell(title, text string) {}
