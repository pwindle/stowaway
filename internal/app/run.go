package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"stowaway/internal/repo"
)

// openForJob opens the repository up to date. Destinations that were down are
// given another chance.
func (a *App) openForJob(ctx context.Context, cfg Config) (*openRepo, error) {
	st := a.loadState()
	stale := len(st.Down) > 0 || len(st.Behind) > 0
	a.mu.Lock()
	stale = stale || len(a.down) > 0
	a.down, a.behind = map[string]string{}, map[string]bool{}
	a.mu.Unlock()
	if stale {
		a.retire()
	}
	o, err := a.openCurrent(ctx)
	if err != nil {
		if len(cfg.Destinations) == 1 && ctx.Err() == nil {
			a.markDown(map[string]string{cfg.Destinations[0].Name: reason(err, cfg.Destinations[0])})
		}
		return nil, err
	}
	a.markDown(o.s.down)
	if err := o.r.Refresh(ctx); err != nil {
		if len(cfg.Destinations) == 1 && ctx.Err() == nil {
			a.markDown(map[string]string{cfg.Destinations[0].Name: reason(err, cfg.Destinations[0])})
		}
		return nil, err
	}
	o.refreshed = time.Now()
	return o, nil
}

func (a *App) markDown(down map[string]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	maps.Copy(a.down, down)
}

func (a *App) saveStats(ctx context.Context, r *repo.Repo) {
	st, err := r.Stats(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logf("measuring the backup: %v", err)
		}
		return
	}
	now := a.now()
	a.updateState(func(s *state) { s.Stats, s.StatsTime = st, now })
}

// StartBackup backs up the configured sources. force reads every file again,
// even those that look unchanged.
func (a *App) StartBackup(trigger string, force bool) (*Job, error) {
	return a.startJob(JobBackup, trigger, func(ctx context.Context, r *running, cfg Config) error {
		r.progress(repo.Progress{Phase: "opening"})
		o, err := a.openForJob(ctx, cfg)
		if err != nil {
			return err
		}
		st := a.loadState()
		rehash := force || cfg.RehashDays > 0 && !st.LastRehash.IsZero() &&
			a.now().Sub(st.LastRehash) >= time.Duration(cfg.RehashDays)*24*time.Hour
		host, _ := os.Hostname()
		o.tee.start(ctx, cfg)
		defer o.tee.stop()
		snap, err := o.r.Backup(ctx, repo.BackupOptions{
			Sources:           cfg.Sources,
			Excludes:          append(slices.Clone(cfg.Excludes), a.ownExcludes(cfg.places())...),
			NoDefaultExcludes: cfg.NoDefaultExcludes,
			IncludeCloudFiles: cfg.IncludeCloudFiles,
			ForceRehash:       rehash,
			Host:              host,
			Progress:          r.progress,
			OnError:           func(path string, err error) { a.logf("%s: %v", path, err) },
		})
		if err != nil {
			return err
		}
		// The snapshot it was compared with says more than what this computer
		// remembers, which may be nothing after a reinstallation.
		prev := st.LastBackup
		if snap.Parent != "" {
			if p, err := o.r.Snapshot(ctx, snap.Parent); err == nil {
				prev = p
			}
		}
		if al := suspicious(prev, snap); al != nil {
			a.updateState(func(s *state) {
				if s.Alarm == nil {
					s.Alarm = al
				}
			})
		}
		if rehash || st.LastRehash.IsZero() {
			now := a.now()
			a.updateState(func(s *state) { s.LastRehash = now })
		}
		a.saveStats(ctx, o.r)
		r.edit(func(j *Job) {
			j.SnapshotID, j.Result = snap.ID, snap
			j.Summary = backupSummary(snap)
			if snap.Partial() {
				j.State = JobPartial
			}
		})
		return nil
	})
}

func backupSummary(s *repo.Snapshot) string {
	st := s.Stats
	var parts []string
	if st.FilesNew > 0 {
		parts = append(parts, plural(st.FilesNew, "new file", "new files"))
	}
	if st.FilesChanged > 0 {
		parts = append(parts, plural(st.FilesChanged, "changed file", "changed files"))
	}
	out := "Nothing had changed among " + files(st.Files) + " (" + size(st.Bytes) + "), checked in " + took(st.Duration) + "."
	if len(parts) > 0 || st.BytesUploaded > 0 && st.BytesNew > 0 {
		what := strings.Join(parts, " and ")
		if what == "" {
			what = files(st.Files)
		}
		out = fmt.Sprintf("Backed up %s (%s), uploaded %s in %s.", what, size(st.BytesNew), size(st.BytesUploaded), took(st.Duration))
	}
	if st.Errors > 0 {
		out += " " + files(st.Errors) + " could not be read."
	}
	return out
}

// recordBackup keeps what the schedule and the status page need to know.
func (a *App) recordBackup(j Job) {
	a.updateState(func(s *state) {
		s.LastAttempt = j.Started
		switch j.State {
		case JobDone, JobPartial:
			s.LastSuccess, s.Failures, s.LastError, s.SkipUntil = j.Finished, 0, "", time.Time{}
			if s.FirstSuccess.IsZero() {
				s.FirstSuccess = j.Finished
			}
			if snap, ok := j.Result.(*repo.Snapshot); ok {
				c := *snap
				c.Errors, c.Silent = nil, nil
				s.LastBackup = &c
			}
		case JobFailed:
			s.Failures++
			s.LastError = j.Error
			s.LastAttempt = j.Finished
		case JobCancelled:
			// Do not start again straight away against the user's wish.
			s.SkipUntil = j.Finished.Add(time.Hour)
			if c := a.Config(); c.Schedule.Mode == ScheduleInterval {
				s.SkipUntil = j.Finished.Add(time.Duration(c.Schedule.EveryMinutes) * time.Minute)
			}
		}
	})
}

// StartRestore restores from a snapshot, out of the main backup or, if that
// cannot be reached, out of a copy.
func (a *App) StartRestore(opts repo.RestoreOptions) (*Job, error) {
	return a.StartRestoreFrom("", opts)
}

// StartRestoreFrom restores out of the copy with that name.
func (a *App) StartRestoreFrom(from string, opts repo.RestoreOptions) (*Job, error) {
	if from != "" {
		cfg, err := a.config()
		if err != nil {
			return nil, err
		}
		if cfg.copyNamed(from) < 0 {
			return nil, fmt.Errorf("copy %q: %w", from, repo.ErrNotFound)
		}
	}
	return a.startJob(JobRestore, "user", func(ctx context.Context, r *running, cfg Config) error {
		r.progress(repo.Progress{Phase: "opening"})
		o, used, err := a.openForRestore(ctx, cfg, from)
		if err != nil {
			return err
		}
		if used != "" {
			defer o.close()
		}
		ro := opts
		ro.Progress = func(p repo.Progress) {
			r.progress(p)
			if opts.Progress != nil {
				opts.Progress(p)
			}
		}
		ro.OnError = func(path string, err error) {
			a.logf("%s: %v", path, err)
			if opts.OnError != nil {
				opts.OnError(path, err)
			}
		}
		res, err := o.r.Restore(ctx, ro)
		if err != nil {
			return err
		}
		r.edit(func(j *Job) {
			verb := "Restored"
			if opts.DryRun {
				verb = "Would restore"
			}
			j.Result = res
			j.Summary = fmt.Sprintf("%s %s (%s) in %s.", verb, files(res.Files), size(res.Bytes), took(res.Duration))
			if res.Skipped > 0 {
				j.Summary += " " + files(res.Skipped) + " already there and left alone."
			}
			if n := int64(len(res.Errors)); n > 0 {
				j.State = JobPartial
				j.Summary += " " + files(n) + " could not be restored."
			}
			if res.Stale > 0 {
				j.Summary += " " + plural(res.Stale, "file is an older version, because it", "files are older versions, because they") +
					" could not be read when this backup was made."
			}
			if used != "" {
				j.Summary += fmt.Sprintf(" The files came from the copy %q", used)
				if from == "" {
					j.Summary += ", as the main backup could not be reached"
				}
				j.Summary += "."
			}
		})
		return nil
	})
}

// openForRestore also says which copy it opened, or "" for the main backup.
func (a *App) openForRestore(ctx context.Context, cfg Config, from string) (*openRepo, string, error) {
	if from != "" {
		return a.openFromCopy(ctx, cfg, from)
	}
	o, err := a.openForJob(ctx, cfg)
	if err == nil || len(cfg.Copies) == 0 || ctx.Err() != nil {
		return o, "", err
	}
	a.logf("the main backup cannot be reached: %v", err)
	c, name, cerr := a.openFromCopy(ctx, cfg, "")
	if cerr != nil {
		a.logf("%v", cerr)
		return nil, "", err
	}
	return c, name, nil
}

// StartCheck verifies the repository.
func (a *App) StartCheck(trigger string, opts repo.CheckOptions) (*Job, error) {
	return a.startJob(JobCheck, trigger, func(ctx context.Context, r *running, cfg Config) error {
		now := a.now()
		a.updateState(func(s *state) { s.CheckAttempt = now })
		r.progress(repo.Progress{Phase: "opening"})
		o, err := a.openForJob(ctx, cfg)
		if err != nil {
			return err
		}
		co := opts
		co.Progress = func(p repo.Progress) {
			r.progress(p)
			if opts.Progress != nil {
				opts.Progress(p)
			}
		}
		res, err := o.r.Check(ctx, co)
		if err != nil {
			return err
		}
		var bad string
		if !res.OK() {
			bad = plural(int64(len(res.Problems)), "problem", "problems") + ", first: " + res.Problems[0]
		}
		now = a.now()
		a.updateState(func(s *state) {
			if opts.ReadData {
				s.LastCheck = now
			}
			switch {
			case bad != "":
				s.CheckFailed = bad
			case opts.ReadData:
				s.LastVerified = now
				// A sample may simply have missed the damage.
				if opts.SampleBytes == 0 {
					s.CheckFailed = ""
				}
			}
		})
		r.edit(func(j *Job) {
			j.Result = res
			if bad == "" {
				j.Summary = fmt.Sprintf("No problems found in %s; %s downloaded and verified.",
					plural(int64(res.Snapshots), "backup", "backups"), size(res.BytesRead))
			}
		})
		if bad != "" {
			return errors.New("the check found " + bad)
		}
		return nil
	})
}

// StartPrune forgets snapshots the retention policy no longer keeps and frees
// their space. With dryRun it only reports.
func (a *App) StartPrune(trigger string, dryRun bool) (*Job, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	errAppendOnly := errors.New("this computer only adds backups (append only) and never deletes them")
	if cfg.AppendOnly && !dryRun {
		return nil, errAppendOnly
	}
	if err := a.loadState().mayDelete(); err != nil && !dryRun {
		return nil, err
	}
	return a.startJob(JobPrune, trigger, func(ctx context.Context, r *running, cfg Config) error {
		if cfg.AppendOnly && !dryRun {
			return errAppendOnly // set a moment ago
		}
		// A backup that ended a moment ago may have raised the alarm.
		if err := a.loadState().mayDelete(); err != nil && !dryRun {
			return err
		}
		now := a.now()
		if !dryRun {
			a.updateState(func(s *state) { s.PruneAttempt = now })
		}
		r.progress(repo.Progress{Phase: "opening"})
		o, err := a.openForJob(ctx, cfg)
		if err != nil {
			return err
		}
		host, _ := os.Hostname()
		forgot, err := o.r.Forget(ctx, cfg.Retention, repo.ForgetOptions{Host: host, DryRun: dryRun})
		if err != nil {
			return err
		}
		po := a.pruneOptions(cfg)
		po.DryRun, po.Progress = dryRun, r.progress
		res, err := o.r.Prune(ctx, po)
		if err != nil {
			return err
		}
		a.saveStats(ctx, o.r)
		if !dryRun {
			now = a.now()
			a.updateState(func(s *state) { s.LastPrune = now })
		}
		r.edit(func(j *Job) {
			verb := "Removed"
			if dryRun {
				verb = "Would remove"
			}
			j.Result = res
			j.Summary = fmt.Sprintf("%s %s, moved %s to the trash and permanently deleted %s.", verb,
				plural(int64(len(forgot.Remove)), "old backup", "old backups"), size(res.TrashedBytes), size(res.DeletedBytes))
		})
		return nil
	})
}

// pruneOptions takes the most expensive terms of all destinations.
func (a *App) pruneOptions(cfg Config) repo.PruneOptions {
	po := repo.PruneOptions{Grace: time.Duration(cfg.TrashDays) * 24 * time.Hour}
	cat, err := a.catalog()
	if err != nil {
		a.logf("%v", err)
		return po
	}
	for _, d := range cfg.Destinations {
		if p, ok := cat.Plan(d.PlanID); ok {
			po.StorageUSDPerGBMonth = max(po.StorageUSDPerGBMonth, p.StorageUSDPerTBMonth/1000)
			po.EgressUSDPerGB = max(po.EgressUSDPerGB, p.EgressUSDPerGB)
			po.MinRetention = max(po.MinRetention, time.Duration(p.MinRetentionDays)*24*time.Hour)
		}
	}
	return po
}
