// Package tray shows Stowaway next to the clock of the Windows taskbar.
package tray

import "context"

// Look is what the icon tells at a glance.
type Look int

// The looks.
const (
	OK Look = iota
	Busy
	Problem
	Paused
)

// State is what the icon shows. Tip is the text when pointing at it.
type State struct {
	Look Look
	Tip  string
}

// Item is one line of the menu. Without Do it cannot be chosen, and without Text
// it is a line between groups.
type Item struct {
	Text string
	Main bool // what a click on the icon does as well; shown in bold
	Do   func()
}

// Options describes the icon.
type Options struct {
	States <-chan State
	Menu   func() []Item // asked each time the menu opens
}

// Run shows the icon until ctx ends. It returns at once where there is no tray.
func Run(ctx context.Context, o Options) error { return run(ctx, o) }
