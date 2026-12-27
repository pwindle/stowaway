package app

import (
	"context"
	"errors"
	"os"
	"time"

	"stowaway/internal/repo"
)

// RetentionPreview says what a policy would do to the backups there are now.
type RetentionPreview struct {
	Keep   int       `json:"keep"`
	Remove int       `json:"remove"`
	Others int       `json:"others"`          // of other computers, which it does not touch
	Oldest time.Time `json:"oldest,omitzero"` // the oldest one kept
	// UndoDays is how long deleted backups can be brought back.
	UndoDays int `json:"undo_days"`
}

// PreviewRetention tries a policy without deleting anything.
func (a *App) PreviewRetention(ctx context.Context, p repo.Policy) (*RetentionPreview, error) {
	r, err := a.Repo(ctx)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	res, err := r.Forget(ctx, p, repo.ForgetOptions{Host: host, DryRun: true})
	if err != nil {
		return nil, err
	}
	all, err := r.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	out := &RetentionPreview{Keep: len(res.Keep), Remove: len(res.Remove), Others: len(all) - len(res.Keep) - len(res.Remove), UndoDays: a.Config().TrashDays}
	for _, s := range res.Keep {
		if out.Oldest.IsZero() || s.Time.Before(out.Oldest) {
			out.Oldest = s.Time
		}
	}
	return out, nil
}

func (a *App) grace() time.Duration { return time.Duration(a.Config().TrashDays) * day }

// RemovedSnapshots lists deleted backups that can still be brought back.
func (a *App) RemovedSnapshots(ctx context.Context) ([]repo.Removed, error) {
	r, err := a.Repo(ctx)
	if err != nil {
		return nil, err
	}
	return r.RemovedSnapshots(ctx, a.grace())
}

// RestoreRemoved brings deleted backups back, given their full IDs. They stay
// until somebody deletes them by hand.
func (a *App) RestoreRemoved(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return errors.New("no backup was chosen")
	}
	return a.changing(ctx, func(r *repo.Repo) error { return r.RestoreRemoved(ctx, ids) })
}

// Pin keeps a backup whatever the history setting says, or stops doing so.
func (a *App) Pin(ctx context.Context, id string, on bool) error {
	return a.changing(ctx, func(r *repo.Repo) error { return r.Pin(ctx, id, on) })
}

// changing runs fn with the main backup, never with a copy, while no job runs.
func (a *App) changing(ctx context.Context, fn func(*repo.Repo) error) error {
	lock, err := a.lockJobs()
	if err != nil {
		return err
	}
	defer lock.unlock()
	o, err := a.openCurrent(ctx)
	if err != nil {
		return err
	}
	return fn(o.r)
}
