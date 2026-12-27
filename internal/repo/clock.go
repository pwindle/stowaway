package repo

import (
	"context"
	"fmt"
	"time"
)

// What gets deleted depends on dates, and computers' clocks are sometimes wrong
// by years: an empty battery, a dual boot, a mistyped date. The time that the
// storage puts on our lock is a second opinion.

const (
	clockSlack = time.Hour      // clocks may differ by this much without anybody minding
	clockLimit = 24 * time.Hour // beyond this, nothing is deleted
)

// compareClocks finds out how far the clock of the storage is ahead of ours. It
// has just stored the object key, not earlier than before.
func (r *Repo) compareClocks(ctx context.Context, key string, before time.Time) {
	r.skew.Store(0)
	info, err := r.be.Stat(ctx, key)
	at := info.ModTime
	if r.storageTime != nil {
		at = r.storageTime()
	}
	if err != nil || at.Year() < 2020 {
		return // unknown, or a clock that is not even set
	}
	after := r.now()
	switch {
	case at.Before(before):
		r.skew.Store(int64(at.Sub(before)))
	case at.After(after):
		r.skew.Store(int64(at.Sub(after)))
	}
	if d := time.Duration(r.skew.Load()); d.Abs() > clockSlack {
		r.warn("the clock of this computer says %s, the one of the storage %s", clockTime(after), clockTime(after.Add(d)))
	}
}

func clockTime(t time.Time) string { return t.Local().Format("2 January 2006 15:04") }

// deletionTime is the time to go by when old things are deleted: of the two
// clocks the one that is behind, so that everything looks younger. It fails if
// they are so far apart that one must be wrong.
func (r *Repo) deletionTime() (time.Time, error) {
	now, skew := r.now(), time.Duration(r.skew.Load())
	if skew.Abs() > clockLimit {
		return now, fmt.Errorf("nothing old was deleted, because it is unclear what day it is: this computer says %s, and the storage says %s; set the clock that is wrong",
			clockTime(now), clockTime(now.Add(skew)))
	}
	return now.Add(min(0, skew)), nil
}

// backupTime is the date for a new snapshot. If the clocks disagree, it is the
// earliest one that is not before the newest snapshot: a snapshot from the
// future would pass for the newest one for years.
func (r *Repo) backupTime(newest time.Time) time.Time {
	now, skew := r.now(), time.Duration(r.skew.Load())
	theirs := now.Add(skew)
	if skew.Abs() <= clockSlack || theirs.Before(newest.Add(-clockSlack)) {
		return now
	}
	if now.Before(newest.Add(-clockSlack)) || theirs.Before(now) {
		return theirs
	}
	return now
}

// fromFuture reports whether a snapshot is dated by a clock that was ahead.
func fromFuture(s *Snapshot, now time.Time) bool { return s.Time.After(now.Add(clockSlack)) }
