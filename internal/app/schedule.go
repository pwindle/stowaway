package app

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"stowaway/internal/repo"
)

const (
	tickEvery  = 30 * time.Second
	sleptAfter = 3 * time.Minute // a gap this long means the computer was asleep
	maxJitter  = 2 * time.Minute
	minBackoff = 5 * time.Minute
	maxBackoff = 6 * time.Hour
	retryAfter = 6 * time.Hour // for failed prunes and checks
	lookEvery  = 5 * time.Minute
)

// scheduler is only used by the goroutine running the schedule.
type scheduler struct {
	lastTick  time.Time
	lookedAt  time.Time // when problems were last looked for
	holdUntil time.Time
	jitter    func() time.Duration // nil: random up to maxJitter
}

func backoff(failures int) time.Duration {
	d := minBackoff
	for i := 1; i < failures && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// dailyAt is the time "HH:MM" on the given day. A time skipped by a daylight
// saving change moves with it; a repeated one happens once.
func dailyAt(day time.Time, at string, shift int) time.Time {
	t, _ := time.Parse("15:04", at)
	return time.Date(day.Year(), day.Month(), day.Day()+shift, t.Hour(), t.Minute(), 0, 0, day.Location())
}

// nextBackup says when the next backup is due; a time in the past means now.
// It is zero when backups only run by hand.
func nextBackup(sch Schedule, st state, now time.Time) time.Time {
	last := st.LastSuccess
	if last.After(now.Add(5 * time.Minute)) {
		last = time.Time{} // the clock was set back; do not wait for the future
	}
	var next time.Time
	switch sch.Mode {
	case ScheduleInterval:
		next = now
		if !last.IsZero() {
			next = last.Add(time.Duration(sch.EveryMinutes) * time.Minute)
		}
	case ScheduleDaily:
		prev := dailyAt(now, sch.At, 0)
		following := dailyAt(now, sch.At, 1)
		if prev.After(now) {
			prev, following = dailyAt(now, sch.At, -1), prev
		}
		switch {
		case last.IsZero():
			next = now
		case last.Before(prev):
			next = prev
		default:
			next = following
		}
	default:
		return time.Time{}
	}
	if st.Failures > 0 {
		at := st.LastAttempt
		if at.After(now) {
			at = now
		}
		if retry := at.Add(backoff(st.Failures)); retry.After(next) {
			next = retry
		}
	}
	if st.SkipUntil.After(next) && st.SkipUntil.Before(now.Add(32*24*time.Hour)) {
		next = st.SkipUntil
	}
	return next
}

// since is the time passed, treating times in the future (a clock that was set
// back) as long ago.
func since(now, t time.Time) time.Duration {
	if d := now.Sub(t); d >= -5*time.Minute {
		return d
	}
	return 1<<63 - 1
}

// dueJob is the job the schedule should start now, or "".
func dueJob(cfg Config, st state, now time.Time) string {
	if st.Paused || cfg.RestoreOnly {
		return ""
	}
	if next := nextBackup(cfg.Schedule, st, now); !next.IsZero() && !next.After(now) {
		return JobBackup
	}
	const day = 24 * time.Hour
	redundant := len(cfg.Destinations) > 1
	if redundant && len(st.Behind) > 0 && len(st.Down) == 0 &&
		(!st.HealAfter.After(now) || st.HealAfter.After(now.Add(25*time.Hour))) {
		return JobHeal
	}
	if copyDue(cfg, st, now) {
		return JobCopy
	}
	// Deleting needs every destination, so with one away it can only fail.
	away := redundant && len(st.Down)+len(st.Behind) > 0
	if !cfg.AppendOnly && st.mayDelete() == nil && !away && !st.LastSuccess.IsZero() && st.LastSuccess.After(st.LastPrune) &&
		since(now, st.LastPrune) >= 23*time.Hour && since(now, st.PruneAttempt) >= retryAfter {
		return JobPrune
	}
	if cfg.VerifyDays > 0 && !st.FirstSuccess.IsZero() {
		last := st.LastCheck
		if last.IsZero() {
			last = st.FirstSuccess
		}
		if since(now, last) >= time.Duration(cfg.VerifyDays)*day && since(now, st.CheckAttempt) >= retryAfter {
			return JobCheck
		}
	}
	return ""
}

// tick starts whatever is due, and returns the job it started.
func (a *App) tick() (*Job, error) {
	cfg, err := a.config()
	if errors.Is(err, ErrNotConfigured) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := a.now()
	s := &a.sched
	// After starting up or waking, wait a moment: the network may not be there
	// yet, and many computers wake at the same time.
	if s.lastTick.IsZero() || now.Sub(s.lastTick) > sleptAfter || now.Before(s.lastTick.Add(-time.Minute)) {
		wait := rand.N(maxJitter)
		if s.jitter != nil {
			wait = s.jitter()
		}
		s.holdUntil = now.Add(wait)
		s.lookedAt = now.Add(10 * time.Minute) // a chance to catch up before complaining
	}
	s.lastTick = now
	if now.Before(s.holdUntil) {
		return nil, nil
	}
	st := a.loadState()
	a.dropOldSecrets(cfg, st, now)
	kind := dueJob(cfg, st, now)
	if kind == "" || cfg.Schedule.OnlyOnAC && !a.onAC() {
		return nil, nil
	}
	var j *Job
	switch kind {
	case JobBackup:
		j, err = a.StartBackup("schedule", false)
	case JobHeal:
		j, err = a.startHeal("schedule", false)
	case JobCopy:
		j, err = a.startCopy("schedule", "", false)
	case JobPrune:
		j, err = a.StartPrune("schedule", false)
	case JobCheck:
		j, err = a.StartCheck("schedule", sampleCheck(cfg))
	}
	if errors.Is(err, ErrBusy) {
		return nil, nil
	}
	return j, err
}

// sampleCheck downloads and verifies a random part of the backup.
func sampleCheck(cfg Config) repo.CheckOptions {
	return repo.CheckOptions{ReadData: true, SampleBytes: int64(cfg.VerifyMB) << 20}
}

// RunSchedule runs scheduled backups, repairs, prunes, and sample checks, and
// reports problems, until ctx ends. A job still running then is left to Close.
func (a *App) RunSchedule(ctx context.Context) error {
	a.scheduling.Store(true)
	defer a.scheduling.Store(false)
	for {
		if _, err := a.tick(); err != nil {
			a.logf("schedule: %v", err)
		}
		if now := a.now(); now.Sub(a.sched.lookedAt) >= lookEvery && a.runningJob() == nil {
			a.sched.lookedAt = now
			a.report(ctx)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.clock.After(tickEvery):
		}
	}
}
