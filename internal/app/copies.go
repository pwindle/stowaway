package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"stowaway/internal/migrate"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

// A copy is a second, complete backup in another place, typically a drive at
// home next to storage in the cloud. Unlike a destination of a redundant set it
// may be away for weeks: backups go on without it, and it catches up when it is
// back. It holds the same encrypted objects as the main backup, so it can be
// opened, restored from, and moved to like any other.

const (
	// keepDeleted is how long a copy keeps what the main backup no longer has.
	// Whoever deletes the main backup has not deleted the copy.
	keepDeleted = 30 * 24 * time.Hour
	// copyRetry is how long to wait after a copy could not be reached.
	copyRetry = time.Hour
	// copyStale is how old a copy gets before somebody should plug it in.
	copyStale = 14 * 24 * time.Hour
)

// copyState is what is known about one copy.
type copyState struct {
	Synced   time.Time `json:"synced,omitzero"` // start of the last run that completed it
	Attempt  time.Time `json:"attempt,omitzero"`
	Down     string    `json:"down,omitempty"`      // why the last run failed
	Verified time.Time `json:"verified,omitzero"`   // when a sample was last read back
	Replaced int       `json:"replaced,omitempty"`  // damaged objects written again so far
	Damaged  string    `json:"damaged,omitempty"`   // damage that could not be replaced
	OnlyHere []string  `json:"only_here,omitempty"` // snapshots that vanished from the main backup
}

// places are all destinations including copies. Their names are unique, as
// secrets are stored by name.
func (c Config) places() []Destination { return append(slices.Clone(c.Destinations), c.Copies...) }

func (c Config) copyNamed(name string) int {
	return slices.IndexFunc(c.Copies, func(d Destination) bool { return d.Name == name })
}

func (a *App) editCopy(name string, edit func(*copyState)) {
	a.updateState(func(s *state) {
		if s.Copies == nil {
			s.Copies = map[string]copyState{}
		}
		c := s.Copies[name]
		edit(&c)
		s.Copies[name] = c
	})
}

// openCopy opens the storage of one copy.
func (a *App) openCopy(ctx context.Context, d DestinationInput, attempts int) (storage.Backend, error) {
	b, err := openBackend(ctx, d, true)
	if err != nil {
		return nil, err
	}
	b = storage.WithRetry(b, storage.RetryOptions{Attempts: attempts})
	if d.Type != "local" {
		b = storage.WithLimits(b, a.up, a.downLim)
	}
	return b, nil
}

// reachableCopies opens the copies that are there now, so that a new destination
// can be compared with them.
func (a *App) reachableCopies(ctx context.Context, cfg Config) (members []member, done func()) {
	dests, err := a.copySecrets(cfg)
	if err != nil {
		a.logf("%v", err)
	}
	for _, d := range dests {
		if !copyReady(d.Destination) {
			continue
		}
		b, err := a.openCopy(ctx, d, 1)
		if err != nil {
			a.logf("%v", err)
			continue
		}
		members = append(members, member{d.Name, b})
	}
	return members, func() {
		for _, m := range members {
			m.backend.Close()
		}
	}
}

// AddCopy starts keeping a copy of the backup at d. The place must be empty, or
// hold an earlier copy of the same backup. The next copy job fills it.
func (a *App) AddCopy(ctx context.Context, d DestinationInput) error {
	d, err := a.resolve(d)
	if err != nil {
		return err
	}
	lock, err := a.lockJobs()
	if err != nil {
		return err
	}
	defer lock.unlock()
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if cfg.RestoreOnly {
		return errRestoreOnly
	}
	if err := validatePlaces(append(cfg.places(), d.Destination)); err != nil {
		return err
	}
	for _, o := range cfg.places() {
		if d.Type == o.Type && maps.Equal(d.Params, o.Params) {
			return fmt.Errorf("%q already keeps the backup there; choose another place", o.Name)
		}
	}
	main, err := a.openCurrent(ctx)
	if err != nil {
		return err
	}
	exists, err := a.TestDestination(ctx, d)
	if err != nil {
		return err
	}
	b, err := a.openCopy(ctx, d, 0)
	if err != nil {
		return err
	}
	defer b.Close()
	copies, done := a.reachableCopies(ctx, cfg)
	defer done()
	if err := distinct(ctx, member{d.Name, b}, append(slices.Clone(main.s.members), copies...)); err != nil {
		return err
	}
	if exists {
		want, err := main.s.backend.Get(ctx, "config", 0, -1)
		if err != nil {
			return err
		}
		if got, err := b.Get(ctx, "config", 0, -1); err != nil {
			return err
		} else if !bytes.Equal(got, want) {
			return fmt.Errorf("destination %q already holds another backup; choose an empty folder or bucket", d.Name)
		}
	}
	for _, k := range d.SecretKeys {
		if err := a.secrets.Set(secretUser(cfg.SecretRef, d.Name, k), d.Secrets[k]); err != nil {
			return err
		}
	}
	err = a.editConfig(func(cur Config) (Config, error) {
		if storageKey(cur) != storageKey(cfg) {
			return cur, errors.New("the destinations changed meanwhile")
		}
		cur.Copies = append(cur.Copies, d.Destination)
		return cur, nil
	})
	if err != nil {
		a.forgetLogins(cfg.SecretRef, []Destination{d.Destination})
		return err
	}
	a.updateState(func(s *state) { delete(s.Copies, d.Name) })
	a.retire()
	a.emitStatus()
	return nil
}

// RemoveCopy stops keeping a copy. What is stored there stays.
func (a *App) RemoveCopy(name string) error {
	lock, err := a.lockJobs()
	if err != nil {
		return err
	}
	defer lock.unlock()
	var ref string
	var gone []Destination
	err = a.editConfig(func(cur Config) (Config, error) {
		i := cur.copyNamed(name)
		if i < 0 {
			return cur, fmt.Errorf("copy %q: %w", name, repo.ErrNotFound)
		}
		ref, gone = cur.SecretRef, []Destination{cur.Copies[i]}
		cur.Copies = slices.Delete(cur.Copies, i, i+1)
		return cur, nil
	})
	if err != nil {
		return err
	}
	if err := a.forgetLogins(ref, gone); err != nil {
		a.logf("deleting the credentials of a copy: %v", err)
	}
	a.updateState(func(s *state) { delete(s.Copies, name) })
	a.retire()
	a.emitStatus()
	return nil
}

// copySecrets reads the credentials of the copies in cfg.
func (a *App) copySecrets(cfg Config) ([]DestinationInput, error) {
	cfg.Destinations = cfg.Copies
	return a.loadSecrets(cfg)
}

// tee writes new data to the copies while a backup uploads it, which saves
// downloading it again. Only packs are written: a snapshot or index must never
// be at a copy before everything it refers to, and that is up to the copy job.
type tee struct {
	storage.Backend
	app *App

	mu     sync.Mutex
	copies map[string]storage.Backend // those reachable during this backup
}

// start opens the copies that are there. It is not an error if none is.
func (t *tee) start(ctx context.Context, cfg Config) {
	dests, err := t.app.copySecrets(cfg)
	if err != nil {
		t.app.logf("%v", err)
	}
	open := map[string]storage.Backend{}
	for _, d := range dests {
		if !copyReady(d.Destination) {
			continue
		}
		b, err := t.app.openCopy(ctx, d, 2)
		if err != nil {
			t.app.logf("%v", err)
			continue
		}
		open[d.Name] = b
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.copies = open
}

func (t *tee) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range t.copies {
		b.Close()
	}
	t.copies = nil
}

func (t *tee) Put(ctx context.Context, key string, data []byte) error {
	t.mu.Lock()
	copies := maps.Clone(t.copies)
	t.mu.Unlock()
	if len(copies) == 0 || !strings.HasPrefix(key, "data/") {
		return t.Backend.Put(ctx, key, data)
	}
	var wg sync.WaitGroup
	for name, b := range copies {
		wg.Go(func() {
			err := b.Put(ctx, key, data)
			if err == nil || ctx.Err() != nil {
				return
			}
			// Do not let it hold up the rest of the backup.
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.copies[name] == b {
				delete(t.copies, name)
				t.app.logf("copy %q: %v; it catches up after the backup", name, err)
			}
		})
	}
	err := t.Backend.Put(ctx, key, data)
	wg.Wait()
	return err
}

// copyReady reports whether it is worth trying to reach a copy. A drive that is
// not plugged in is normal and must not fill the list of jobs with failures.
func copyReady(d Destination) bool {
	if d.Type != "local" {
		return true
	}
	fi, err := os.Stat(d.Params["path"])
	return err == nil && fi.IsDir()
}

// copyDue reports whether a copy lacks the last backup and may be reachable.
func copyDue(cfg Config, st state, now time.Time) bool {
	if st.CopyAfter.After(now) && st.CopyAfter.Before(now.Add(25*time.Hour)) {
		return false
	}
	return slices.ContainsFunc(cfg.Copies, func(d Destination) bool {
		c := st.Copies[d.Name]
		return st.LastSuccess.After(c.Synced) && (c.Down == "" || since(now, c.Attempt) >= copyRetry) && copyReady(d)
	})
}

// StartCopy brings the copies up to date, or only the one called name. verify
// also reads everything there and replaces what is damaged.
func (a *App) StartCopy(name string, verify bool) (*Job, error) {
	return a.startCopy("user", name, verify)
}

// StartDueCopy brings copies up to date that lack the last backup and can be
// reached, as the schedule would. The job is nil if there is nothing to do.
func (a *App) StartDueCopy() (*Job, error) {
	cfg, err := a.config()
	if err != nil || !copyDue(cfg, a.loadState(), a.now()) {
		return nil, err
	}
	return a.startCopy("schedule", "", false)
}

func (a *App) startCopy(trigger, name string, verify bool) (*Job, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	if len(cfg.Copies) == 0 {
		return nil, errors.New("there is no copy; add one first")
	}
	if name != "" && cfg.copyNamed(name) < 0 {
		return nil, fmt.Errorf("copy %q: %w", name, repo.ErrNotFound)
	}
	return a.startJob(JobCopy, trigger, func(ctx context.Context, r *running, cfg Config) (err error) {
		defer func() {
			// The main backup is out of reach, or the user does not want this now.
			var after time.Time
			switch {
			case ctx.Err() != nil:
				after = a.now().Add(retryAfter)
			case err != nil:
				after = a.now().Add(copyRetry)
			}
			a.updateState(func(s *state) { s.CopyAfter = after })
		}()
		r.progress(repo.Progress{Phase: "opening"})
		main, err := a.openForJob(ctx, cfg)
		if err != nil {
			return err
		}
		dests, err := a.copySecrets(cfg)
		if err != nil {
			a.logf("%v", err)
		}
		hctx, cancel := a.untilBackup(ctx, cfg, verify)
		defer cancel()
		var done []string
		var failed []error
		for _, d := range dests {
			if name != "" && d.Name != name || trigger == "schedule" && !copyReady(d.Destination) {
				continue
			}
			text, err := a.syncCopy(hctx, r, cfg, main, d, verify)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil && hctx.Err() != nil {
				done = append(done, fmt.Sprintf("Copying to %q goes on after the next backup.", d.Name))
				break
			}
			now := a.now()
			a.editCopy(d.Name, func(c *copyState) {
				c.Attempt, c.Down = now, ""
				if err != nil {
					c.Down = reason(err, d.Destination)
				}
			})
			if err != nil {
				failed = append(failed, fmt.Errorf("copy %q: %s", d.Name, reason(err, d.Destination)))
				continue
			}
			done = append(done, text)
		}
		if len(failed) > 0 && len(done) == 0 {
			return errors.Join(failed...)
		}
		r.edit(func(j *Job) {
			for _, err := range failed {
				j.State = JobPartial
				done = append(done, sentence(err.Error()))
			}
			j.Summary = strings.Join(done, " ")
		})
		return nil
	})
}

// untilBackup is ctx, but ends when a scheduled backup is due, if this process
// runs the schedule: work that takes days must not keep backups from running.
func (a *App) untilBackup(ctx context.Context, cfg Config, whole bool) (context.Context, context.CancelFunc) {
	if a.scheduling.Load() && !whole {
		if now, st := a.now(), a.loadState(); !st.Paused {
			if next := nextBackup(cfg.Schedule, st, now); !next.IsZero() {
				return context.WithTimeout(ctx, max(next.Sub(now), healSlice))
			}
		}
	}
	return context.WithCancel(ctx)
}

// syncCopy brings one copy up to date and says what it did.
func (a *App) syncCopy(ctx context.Context, r *running, cfg Config, main *openRepo, d DestinationInput, verify bool) (string, error) {
	started := a.now()
	b, err := a.openCopy(ctx, d, 0)
	if err != nil {
		return "", err
	}
	defer b.Close()
	src := main.s.backend
	res, err := migrate.Copy(ctx, src, b, migrate.Options{Progress: func(p migrate.Progress) {
		r.progress(repo.Progress{Phase: "copying", FilesDone: p.ObjectsDone, FilesTotal: p.ObjectsTotal,
			BytesDone: p.BytesDone, BytesTotal: p.BytesTotal, BytesUploaded: p.BytesDone, Current: d.Name})
	}})
	if errors.Is(err, migrate.ErrOccupied) {
		return "", errors.New("another backup is stored there now")
	}
	if err != nil {
		return "", err
	}
	a.editCopy(d.Name, func(c *copyState) { c.Synced = started })
	text := fmt.Sprintf("%q is up to date", d.Name)
	if res.Copied > 0 {
		text += fmt.Sprintf("; copied %s (%s)", plural(int64(res.Copied), "object", "objects"), size(res.Bytes))
	}

	removed, err := a.tidyCopy(ctx, cfg, main, d.Name, b)
	if err != nil {
		return "", err
	}
	if removed > 0 {
		text += fmt.Sprintf("; removed %s deleted from the backup over 30 days ago", plural(int64(removed), "object", "objects"))
	}

	st := a.loadState().Copies[d.Name]
	if !verify && (cfg.VerifyDays == 0 || since(started, st.Verified) < time.Duration(cfg.VerifyDays)*24*time.Hour) {
		return text + ".", nil
	}
	sample := int64(cfg.VerifyMB) << 20
	if d.Type == "local" {
		sample *= 8 // costs nothing
	}
	if verify {
		sample = 0
	}
	v, err := migrate.Verify(ctx, src, b, sample, func(p migrate.Progress) {
		r.progress(repo.Progress{Phase: "checking", FilesDone: p.ObjectsDone, FilesTotal: p.ObjectsTotal,
			BytesDone: p.BytesDone, BytesTotal: p.BytesTotal, Current: d.Name})
	})
	if err != nil {
		return "", err
	}
	a.editCopy(d.Name, func(c *copyState) {
		c.Verified = started
		c.Replaced += len(v.Replaced)
		if len(v.Failed) > 0 {
			c.Damaged = v.Failed[0]
		} else if verify {
			c.Damaged = ""
		}
	})
	text += fmt.Sprintf("; read %s back", size(v.Bytes))
	if n := len(v.Replaced); n > 0 {
		text += fmt.Sprintf(" and replaced %s", plural(int64(n), "damaged object", "damaged objects"))
	}
	if n := len(v.Failed); n > 0 {
		return "", fmt.Errorf("%s could not be replaced, first: %s", plural(int64(n), "damaged object", "damaged objects"), v.Failed[0])
	}
	return text + ".", nil
}

// StartAdopt puts backups that vanished from the main backup back from a copy.
func (a *App) StartAdopt(name string) (*Job, error) {
	if _, err := a.config(); err != nil {
		return nil, err
	}
	if len(a.loadState().Copies[name].OnlyHere) == 0 {
		return nil, fmt.Errorf("the copy %q has no backup that the main one lacks", name)
	}
	return a.startJob(JobCopy, "user", func(ctx context.Context, r *running, cfg Config) error {
		r.progress(repo.Progress{Phase: "opening"})
		i := cfg.copyNamed(name)
		if i < 0 {
			return fmt.Errorf("copy %q: %w", name, repo.ErrNotFound)
		}
		main, err := a.openForJob(ctx, cfg)
		if err != nil {
			return err
		}
		dests, err := a.copySecrets(cfg)
		at := slices.IndexFunc(dests, func(d DestinationInput) bool { return d.Name == name })
		if at < 0 {
			return errors.Join(err, fmt.Errorf("the copy %q cannot be opened", name))
		}
		b, err := a.openCopy(ctx, dests[at], 0)
		if err != nil {
			return err
		}
		defer b.Close()
		ids, err := main.r.Unexplained(ctx, a.loadState().Copies[name].OnlyHere)
		if err != nil {
			return err
		}
		if err := main.r.Adopt(ctx, b, ids, r.progress); err != nil {
			return err
		}
		a.editCopy(name, func(c *copyState) { c.OnlyHere = nil })
		r.edit(func(j *Job) {
			j.Summary = fmt.Sprintf("Put %s back from the copy %q.", plural(int64(len(ids)), "backup", "backups"), name)
		})
		return nil
	})
}

// LetGo gives up on the backups that only a copy still has. They are deleted
// there in 30 days.
func (a *App) LetGo(ctx context.Context, name string) error {
	return a.changing(ctx, func(r *repo.Repo) error {
		ids := a.loadState().Copies[name].OnlyHere
		if len(ids) == 0 {
			return nil
		}
		if err := r.LetGo(ctx, ids); err != nil {
			return err
		}
		a.editCopy(name, func(c *copyState) { c.OnlyHere = nil })
		a.emitStatus()
		return nil
	})
}

const ledgerFile = "copies.json"

// tidyCopy removes from a copy what the main backup has not had for a long
// time. The ledger remembers since when each object is gone.
func (a *App) tidyCopy(ctx context.Context, cfg Config, main *openRepo, name string, b storage.Backend) (removed int, err error) {
	extras, err := migrate.Extras(ctx, main.s.backend, b)
	if err != nil {
		return 0, err
	}
	ledgers := map[string]map[string]time.Time{}
	path := filepath.Join(a.home, ledgerFile)
	if err := readJSON(path, &ledgers); err != nil {
		a.logf("%v", err) // the waiting time starts again
		ledgers = map[string]map[string]time.Time{}
	}
	id := cfg.RepoID + "/" + name
	old := ledgers[id]
	now := a.now()
	ledger := map[string]time.Time{}
	var due []string
	for _, key := range extras {
		t, ok := old[key]
		if !ok || t.After(now) {
			t = now
		}
		ledger[key] = t
		if now.Sub(t) >= keepDeleted {
			due = append(due, key)
		}
	}
	// A backup that nobody deleted on purpose may be here only.
	var gone []string
	for _, key := range extras {
		if id, ok := strings.CutPrefix(key, "snapshots/"); ok {
			gone = append(gone, id)
		}
	}
	lost, err := main.r.Unexplained(ctx, gone)
	if err != nil {
		return 0, err
	}
	a.editCopy(name, func(c *copyState) { c.OnlyHere = lost })
	st := a.loadState()
	if len(lost) == 0 && len(due) > 0 && !cfg.AppendOnly && st.mayDelete() == nil && st.CheckFailed == "" {
		// The main backup must be whole without them.
		res, err := main.r.Check(ctx, repo.CheckOptions{})
		if err != nil {
			return 0, err
		}
		if !res.OK() {
			a.logf("copy %q keeps everything, as the main backup has problems, first: %s", name, res.Problems[0])
			due = nil
		}
		for _, key := range due {
			if err := b.Delete(ctx, key); err != nil {
				return removed, err
			}
			delete(ledger, key)
			removed++
		}
	}
	if len(ledger) == 0 && len(old) == 0 {
		return removed, nil
	}
	for k := range ledgers { // of copies that are no longer kept
		if repoID, copy, _ := strings.Cut(k, "/"); repoID != cfg.RepoID || cfg.copyNamed(copy) < 0 {
			delete(ledgers, k)
		}
	}
	ledgers[id] = ledger
	return removed, writeJSON(path, ledgers)
}

// readOnly refuses every change, saying why.
type readOnly struct {
	storage.Backend
	why error
}

var (
	// The main backup would never learn of a change to a copy.
	errReadOnly    = errors.New("only a copy of the backup can be reached now, and it cannot be changed")
	errRestoreOnly = errors.New("this computer is set up only to get files back, so it does not change the backup; to back up this computer too, set it up again")
)

func (r readOnly) Put(context.Context, string, []byte) error { return storage.Permanent(r.why) }
func (r readOnly) Delete(context.Context, string) error      { return storage.Permanent(r.why) }

// openFromCopy opens a copy for reading; name "" means whichever is there,
// local ones first.
func (a *App) openFromCopy(ctx context.Context, cfg Config, name string) (*openRepo, string, error) {
	if name != "" && cfg.copyNamed(name) < 0 {
		return nil, "", fmt.Errorf("copy %q: %w", name, repo.ErrNotFound)
	}
	dests, err := a.copySecrets(cfg)
	errs := []error{err}
	slices.SortStableFunc(dests, func(x, y DestinationInput) int {
		return boolInt(x.Type != "local") - boolInt(y.Type != "local")
	})
	device, err := a.secrets.Get(secretUser(cfg.SecretRef, deviceName, deviceSecret))
	if err != nil {
		return nil, "", fmt.Errorf("the key of this computer is missing; run setup again: %w", err)
	}
	for _, d := range dests {
		if name != "" && d.Name != name {
			continue
		}
		b, err := a.openCopy(ctx, d, 0)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s := &stack{backend: readOnly{b, errReadOnly}, traffic: &storage.Stats{}, members: []member{{d.Name, b}}}
		r, err := repo.Open(ctx, s.backend, repo.OpenOptions{
			Unlock:    repo.Unlock{DeviceSecret: device},
			CacheDir:  a.cacheDir(cfg.RepoID),
			OnWarning: func(msg string) { a.logf("%s", msg) },
			ReadOnly:  true,
		})
		if err == nil && r.ID() != cfg.RepoID {
			r.Close()
			err = errors.New("another backup is stored there now")
		}
		if err != nil {
			b.Close()
			errs = append(errs, fmt.Errorf("copy %q: %w", d.Name, err))
			continue
		}
		return &openRepo{r: r, s: s, refreshed: time.Now()}, d.Name, nil
	}
	return nil, "", errors.Join(errs...)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CopyStatus is the state of one copy.
type CopyStatus struct {
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	PlanID   string    `json:"plan_id,omitempty"`
	Synced   time.Time `json:"synced,omitzero"` // the copy has everything backed up before this
	Current  bool      `json:"current"`         // it has the last backup
	Away     bool      `json:"away"`            // a drive that is not plugged in
	Down     string    `json:"down,omitempty"`  // why the last try failed
	Verified time.Time `json:"verified,omitzero"`
	Replaced int       `json:"replaced,omitempty"` // damaged objects repaired so far
	Damaged  string    `json:"damaged,omitempty"`
	OnlyHere int       `json:"only_here,omitempty"` // backups that vanished from the main backup; see App.StartAdopt
}

func copyStatus(cfg Config, st state) []CopyStatus {
	out := []CopyStatus{}
	for _, d := range cfg.Copies {
		c := st.Copies[d.Name]
		out = append(out, CopyStatus{Name: d.Name, Type: d.Type, PlanID: d.PlanID, Synced: c.Synced,
			Current: !c.Synced.IsZero() && !st.LastSuccess.After(c.Synced), Away: !copyReady(d),
			Down: c.Down, Verified: c.Verified, Replaced: c.Replaced, Damaged: c.Damaged, OnlyHere: len(c.OnlyHere)})
	}
	return out
}
