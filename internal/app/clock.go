package app

import "time"

// clock is the time the schedule lives in. Tests replace it so that weeks pass
// in moments.
type clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// now is wall-clock time, without the monotonic reading that stops while a
// computer sleeps.
func (a *App) now() time.Time { return a.clock.Now().Round(0) }
