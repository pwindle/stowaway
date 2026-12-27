package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"time"

	"stowaway/internal/repo"
	"stowaway/internal/storage"
	"stowaway/internal/storage/spread"
)

const stateFile = "state.json"

// state is what Stowaway remembers between runs, apart from the configuration.
type state struct {
	Paused bool `json:"paused,omitempty"`

	LastAttempt  time.Time      `json:"last_attempt,omitzero"` // start of the last backup that ended
	FirstSuccess time.Time      `json:"first_success,omitzero"`
	LastSuccess  time.Time      `json:"last_success,omitzero"`
	SkipUntil    time.Time      `json:"skip_until,omitzero"` // set when the user cancels
	Failures     int            `json:"failures,omitempty"`  // backups failed in a row
	LastError    string         `json:"last_error,omitempty"`
	LastBackup   *repo.Snapshot `json:"last_backup,omitempty"`
	LastRehash   time.Time      `json:"last_rehash,omitzero"`

	LastPrune    time.Time `json:"last_prune,omitzero"`
	PruneAttempt time.Time `json:"prune_attempt,omitzero"`

	LastCheck    time.Time `json:"last_check,omitzero"` // last finished data check
	CheckAttempt time.Time `json:"check_attempt,omitzero"`
	LastVerified time.Time `json:"last_verified,omitzero"`
	CheckFailed  string    `json:"check_failed,omitempty"`

	Down map[string]string `json:"down,omitempty"` // destination -> why
	// Behind lists the destinations that lack data written while they were
	// down, and since when. Healing empties it.
	Behind    map[string]time.Time `json:"behind,omitempty"`
	HealAfter time.Time            `json:"heal_after,omitzero"` // do not try again before

	Copies    map[string]copyState `json:"copies,omitempty"`
	CopyAfter time.Time            `json:"copy_after,omitzero"` // do not start copying by itself before

	Alarm    *alarm    `json:"alarm,omitempty"`
	Vanished *vanished `json:"vanished,omitempty"`

	Notices    map[string]notice     `json:"notices,omitempty"` // problem code -> what was said about it
	OldSecrets map[string]oldSecrets `json:"old_secrets,omitempty"`

	Stats     *repo.Stats `json:"stats,omitempty"`
	StatsTime time.Time   `json:"stats_time,omitzero"`
}

// loadState never fails: the state can be rebuilt by running again. Only what it
// said about dangers cannot, so if it is damaged, the previous version counts,
// and if that is of no use either, the user has to say that all is well.
func (a *App) loadState() state {
	path := filepath.Join(a.home, stateFile)
	s, err := readState(path)
	if err == nil {
		return s
	}
	prev, perr := readState(path + ".bak")
	switch {
	case perr == nil:
		a.logf("%v; using the previous version", err)
		return prev
	case errors.Is(err, fs.ErrNotExist) && errors.Is(perr, fs.ErrNotExist):
		return state{}
	}
	a.logf("%v", err)
	return state{Alarm: &alarm{Lost: true, Time: a.now()}}
}

func readState(path string) (state, error) {
	var s state
	b, err := readFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return state{}, fmt.Errorf("%s is damaged: %w", path, err)
	}
	return s, nil
}

func (a *App) updateState(edit func(*state)) error {
	l, err := waitLock(context.Background(), filepath.Join(a.home, "state.lock"))
	if err != nil {
		return err
	}
	defer l.unlock()
	s := a.loadState()
	edit(&s)
	path := filepath.Join(a.home, stateFile)
	if old, rerr := readFile(path); rerr == nil && json.Valid(old) {
		if err := writeFileAtomic(path+".bak", old); err != nil {
			a.logf("saving the previous state: %v", err)
		}
	}
	err = writeJSON(path, &s)
	if err != nil {
		a.logf("saving the state: %v", err)
	}
	return err
}

func (a *App) clearDown(destination string) {
	a.mu.Lock()
	delete(a.down, destination)
	a.mu.Unlock()
	a.updateState(func(s *state) { delete(s.Down, destination) })
}

// degraded notes that a destination of a redundant set failed at something the
// others made up for.
func (a *App) degraded(d Destination, op string, err error) {
	missing := errors.Is(err, storage.ErrNotExist) || errors.Is(err, spread.ErrUnhealed)
	if op == "put" || missing {
		a.markBehind(d.Name)
	}
	if missing {
		return // it works, and only lacks something
	}
	why := reason(err, d)
	if errors.Is(err, spread.ErrCorrupt) {
		why = "some of the data there is damaged; run a full heal"
	}
	a.markDown(map[string]string{d.Name: why})
}

// markBehind saves at once that a destination lacks data: the program may not
// get to the end of the job.
func (a *App) markBehind(name string) {
	a.mu.Lock()
	known := a.behind[name]
	a.behind[name] = true
	a.mu.Unlock()
	if known {
		return
	}
	now := a.now()
	a.updateState(func(s *state) {
		if _, ok := s.Behind[name]; ok {
			return
		}
		if s.Behind == nil {
			s.Behind = map[string]time.Time{}
		}
		s.Behind[name] = now
	})
}

// healed forgets that destinations lacked data.
func (a *App) healed() {
	a.mu.Lock()
	a.behind = map[string]bool{}
	a.mu.Unlock()
	a.updateState(func(s *state) { s.Behind, s.HealAfter = nil, time.Time{} })
}

func (a *App) downNow() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.down)
}

// SetPaused stops or resumes the schedule.
func (a *App) SetPaused(paused bool) error {
	err := a.updateState(func(s *state) { s.Paused = paused })
	if err == nil {
		a.emitStatus()
	}
	return err
}
