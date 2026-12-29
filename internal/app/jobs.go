package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/repo"
)

const (
	jobsFile      = "jobs.json"
	jobLockFile   = "job.lock"
	historyLen    = 100
	progressEvery = 250 * time.Millisecond
)

// running is the job this process is working on.
type running struct {
	app    *App
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	job      Job
	lastEmit time.Time
}

func (r *running) snapshot() Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.job
}

func (r *running) edit(f func(*Job)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.job)
}

// progress records a report and passes it on a few times a second.
func (r *running) progress(p repo.Progress) {
	r.mu.Lock()
	r.job.Progress = p
	send := time.Since(r.lastEmit) >= progressEvery
	if send {
		r.lastEmit = time.Now()
	}
	j := r.job
	r.mu.Unlock()
	if send {
		r.app.emit(Event{Type: "job", Data: j})
	}
}

// lockJobs takes the lock that keeps the command line tool and the service
// from working at the same time.
func (a *App) lockJobs() (*fileLock, error) {
	// Asking whether a job runs takes the lock for an instant, so try for a
	// little while before giving up.
	for i := 0; ; i++ {
		l, err := tryLock(filepath.Join(a.home, jobLockFile))
		if !errors.Is(err, errLocked) {
			return l, err
		}
		if i == 10 {
			return nil, ErrBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// jobsLocked reports whether some process is running a job.
func (a *App) jobsLocked() bool {
	l, err := tryLock(filepath.Join(a.home, jobLockFile))
	if err != nil {
		return errors.Is(err, errLocked)
	}
	l.unlock()
	return false
}

// startJob runs work in the background. It returns at once.
func (a *App) startJob(kind, trigger string, work func(ctx context.Context, r *running, cfg Config) error) (*Job, error) {
	lock, err := a.lockJobs()
	if err != nil {
		return nil, err
	}
	// Under the lock: a move that just ended has changed the destinations.
	cfg, err := a.config()
	if err != nil {
		lock.unlock()
		return nil, err
	}
	if cfg.RestoreOnly && kind != JobRestore {
		lock.unlock()
		return nil, errRestoreOnly
	}
	if trigger == "" {
		trigger = "user"
	}
	now := a.now()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{app: a, cancel: cancel, done: make(chan struct{}), job: Job{
		ID:   now.UTC().Format("20060102-150405") + "-" + crypto.RandomHex(4),
		Kind: kind, Trigger: trigger, State: JobRunning, Started: now,
	}}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		cancel()
		lock.unlock()
		return nil, errors.New("Stowaway is shutting down")
	}
	a.current = r
	a.jobs.Add(1)
	a.mu.Unlock()
	j := r.snapshot()
	// Holding the lock, any other job marked as running died with its process.
	a.editHistory(func(h []Job) []Job { return append([]Job{j}, interrupted(h)...) })
	a.emit(Event{Type: "job", Data: j})

	go func() {
		var err error
		defer a.jobs.Done()
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("internal error: %v", p)
				a.logf("%v\n%s", err, debug.Stack())
			}
			a.finish(ctx, r, err)
			cancel()
			a.mu.Lock()
			a.current = nil
			a.mu.Unlock()
			lock.unlock()
			close(r.done)
			a.emit(Event{Type: "job", Data: r.snapshot()})
			a.emitStatus()
		}()
		err = work(ctx, r, cfg)
	}()
	return &j, nil
}

func (a *App) finish(ctx context.Context, r *running, err error) {
	r.edit(func(j *Job) {
		j.Finished = a.now()
		switch {
		case err == nil:
			if j.State == JobRunning {
				j.State = JobDone
			}
		case ctx.Err() != nil:
			j.State, j.Summary = JobCancelled, "Cancelled."
		default:
			j.State, j.Error = JobFailed, err.Error()
			if j.Summary == "" {
				j.Summary = sentence(err.Error())
			}
		}
	})
	j := r.snapshot()
	if j.Kind == JobBackup {
		a.recordBackup(j)
	}
	if j.State == JobFailed {
		a.retire() // whatever broke, start afresh next time
	}
	down := a.downNow()
	a.updateState(func(s *state) { s.Down = down })
	a.mu.Lock()
	a.recent[j.ID] = j
	a.mu.Unlock()
	a.editHistory(func(h []Job) []Job {
		if i := slices.IndexFunc(h, func(o Job) bool { return o.ID == j.ID }); i >= 0 {
			h[i] = stored(j)
		}
		return h
	})
}

// stored trims a job for jobs.json.
func stored(j Job) Job {
	if s, ok := j.Result.(*repo.Snapshot); ok && s != nil && len(s.Errors) > 20 {
		c := *s
		c.Errors = c.Errors[:20]
		j.Result = &c
	}
	return j
}

func interrupted(h []Job) []Job {
	for i := range h {
		if h[i].State == JobRunning {
			h[i].State = JobFailed
			h[i].Error = "the program stopped while the job was running"
			h[i].Summary = "Interrupted: the program or the computer stopped while this was running."
		}
	}
	return h
}

func (a *App) history() []Job {
	var h []Job
	if err := readJSON(filepath.Join(a.home, jobsFile), &h); err != nil {
		a.logf("%v", err)
		return nil
	}
	return h
}

func (a *App) editHistory(edit func([]Job) []Job) {
	l, err := waitLock(context.Background(), filepath.Join(a.home, "jobs.lock"))
	if err != nil {
		a.logf("saving the job history: %v", err)
		return
	}
	defer l.unlock()
	h := edit(a.history())
	if len(h) > historyLen {
		h = h[:historyLen]
	}
	a.mu.Lock()
	for id := range a.recent {
		if !slices.ContainsFunc(h, func(j Job) bool { return j.ID == id }) {
			delete(a.recent, id)
		}
	}
	a.mu.Unlock()
	if err := writeJSON(filepath.Join(a.home, jobsFile), h); err != nil {
		a.logf("saving the job history: %v", err)
	}
}

// Jobs lists the last 100 jobs, newest first, including those of other processes.
func (a *App) Jobs() []Job {
	h := a.history()
	busy := a.jobsLocked()
	if !busy {
		// Read again: a job may have finished between reading and looking.
		h = interrupted(a.history())
	}
	a.mu.Lock()
	cur := a.current
	for i := range h {
		if j, ok := a.recent[h[i].ID]; ok {
			h[i] = j
		}
	}
	a.mu.Unlock()
	if cur != nil {
		j := cur.snapshot()
		if i := slices.IndexFunc(h, func(o Job) bool { return o.ID == j.ID }); i >= 0 {
			h[i] = j
		}
	}
	return h
}

// Job finds one job by ID.
func (a *App) Job(id string) (*Job, bool) {
	for _, j := range a.Jobs() {
		if j.ID == id {
			return &j, true
		}
	}
	return nil, false
}

func (a *App) currentJob(id string) *running {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current != nil && a.current.snapshot().ID == id {
		return a.current
	}
	return nil
}

// Wait returns the job once it has finished.
func (a *App) Wait(ctx context.Context, id string) (*Job, error) {
	if r := a.currentJob(id); r != nil {
		select {
		case <-r.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for {
		j, ok := a.Job(id)
		if !ok {
			return nil, fmt.Errorf("job %s: %w", id, repo.ErrNotFound)
		}
		if j.State != JobRunning {
			return j, nil
		}
		select { // it runs in another process
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Cancel asks the running job to stop.
func (a *App) Cancel(id string) error {
	if r := a.currentJob(id); r != nil {
		r.cancel()
		return nil
	}
	j, ok := a.Job(id)
	switch {
	case !ok:
		return fmt.Errorf("job %s: %w", id, repo.ErrNotFound)
	case j.State == JobRunning:
		return errors.New("this job was started by another program; stop it there")
	}
	return nil
}
