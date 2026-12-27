package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
)

const pollEvery = 100 * time.Millisecond

// runJob starts a job, shows its progress, and waits for it. Cancelling the
// context cancels the job and still waits for it to stop.
func (c *cli) runJob(a *app.App, start func() (*app.Job, error)) (*app.Job, error) {
	job, err := start()
	if err != nil || job == nil {
		return nil, err
	}
	p := c.newProgress()
	defer p.clear()
	done := c.ctx.Done()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		j, ok := a.Job(job.ID)
		if !ok {
			return nil, errors.New("the job disappeared before it finished")
		}
		if j.State != app.JobRunning {
			return a.Wait(context.Background(), job.ID) // until the next one can start
		}
		p.update(j.Progress)
		select {
		case <-tick.C:
		case <-done:
			done = nil
			if err := a.Cancel(job.ID); err != nil {
				c.note("Could not cancel: %s", escape(err.Error()))
			}
		}
	}
}

// report prints a finished job and returns the error that sets the exit code.
func (c *cli) report(j *app.Job, asJSON bool) error {
	if asJSON {
		if err := c.printJSON(j); err != nil {
			return err
		}
	} else {
		c.describe(j)
	}
	if r, ok := j.Result.(*repo.CheckResult); ok && r != nil && !r.OK() {
		return exitStatus{code: exitProblems}
	}
	switch j.State {
	case app.JobDone:
		return nil
	case app.JobPartial:
		return exitStatus{code: exitPartial}
	case app.JobCancelled:
		return exitStatus{exitError, "Cancelled. Nothing that was already backed up is lost."}
	}
	switch {
	case strings.Contains(j.Error, app.ErrBusy.Error()):
		return app.ErrBusy
	case strings.Contains(j.Error, "the repository is in use by"):
		return exitStatus{exitBusy, capitalize(j.Error) + ". Wait for it to finish, or run \"stowaway unlock\" if it is no longer running."}
	case j.Error != "":
		return errors.New(j.Error)
	}
	return errors.New("the " + j.Kind + " failed")
}

func (c *cli) describe(j *app.Job) {
	if j.Summary != "" {
		c.say("%s", escape(j.Summary))
	}
	switch r := j.Result.(type) {
	case *repo.Snapshot:
		if r != nil {
			c.describeSnapshot(r)
		}
	case *repo.RestoreResult:
		if r != nil {
			c.say("Files: %d, folders: %d, size: %s, skipped: %d, failed: %d", r.Files, r.Dirs, formatSize(r.Bytes), r.Skipped, len(r.Errors))
			c.fileErrors(r.Errors, int64(len(r.Errors)))
		}
	case *repo.CheckResult:
		if r != nil {
			c.say("Checked %d backups and %d packs; read %s.", r.Snapshots, r.Packs, formatSize(r.BytesRead))
			for _, s := range r.Repaired {
				c.say("Repaired: %s", escape(s))
			}
			for _, p := range r.Problems {
				c.say("Problem: %s", escape(p))
			}
			for _, f := range r.DamagedFiles {
				c.say("Damaged: %s", escape(f))
			}
			if r.OK() {
				c.say("No problems found.")
			} else {
				c.say("Keep the source files. Run \"stowaway backup --force-rehash\" to upload them again, then \"stowaway check\".")
			}
		}
	case *repo.PruneResult:
		if r != nil {
			c.say("In use: %s. Moved to trash: %s. Deleted: %s. Still in trash: %s.",
				formatSize(r.LiveBytes), formatSize(r.TrashedBytes), formatSize(r.DeletedBytes), formatSize(r.PendingBytes))
		}
	}
}

func (c *cli) describeSnapshot(s *repo.Snapshot) {
	st := s.Stats
	if s.ID != "" {
		c.say("Backup %s", shortID(s.ID))
	}
	c.say("Files: %d (%d new, %d changed, %d unchanged), size %s", st.Files, st.FilesNew, st.FilesChanged, st.FilesUnchanged, formatSize(st.Bytes))
	c.say("New data: %s, uploaded: %s", formatSize(st.BytesNew), formatSize(st.BytesUploaded))
	if st.Errors > 0 {
		c.say("%d files could not be read.", st.Errors)
		c.fileErrors(s.Errors, st.Errors)
	}
}

const shownErrors = 10

func (c *cli) fileErrors(errs []repo.FileError, total int64) {
	for i, e := range errs {
		if i == shownErrors {
			break
		}
		c.note("  %s: %s", escape(e.Path), escape(e.Error))
	}
	if total > shownErrors {
		c.note("  ... and %d more (use --json for the full list)", total-shownErrors)
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (c *cli) backup(f *flags, args []string) error {
	force := f.Bool("force-rehash", false, "read every file again, even if it looks unchanged")
	dry := f.Bool("dry-run", false, "show what would be backed up without uploading")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	if *dry {
		return c.backupDryRun(*force, *asJSON)
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	j, err := c.runJob(a, func() (*app.Job, error) { return a.StartBackup("user", *force) })
	if err != nil {
		return err
	}
	result := c.report(j, *asJSON)
	if c.ctx.Err() == nil && (j.State == app.JobDone || j.State == app.JobPartial) {
		c.finishCopies(a)
	}
	return result
}

// finishCopies does what the background service would do next. The backup is
// complete without it, so a failure is only mentioned.
func (c *cli) finishCopies(a *app.App) {
	j, err := c.runJob(a, a.StartDueCopy)
	switch {
	case errors.Is(err, app.ErrBusy): // the service has begun with it
	case err != nil:
		c.note("Second copy: %s", escape(err.Error()))
	case j != nil && j.Error != "":
		c.note("Second copy: %s", escape(j.Error))
	case j != nil:
		c.note("Second copy: %s", escape(j.Summary))
	}
}

func (c *cli) backupDryRun(force, asJSON bool) error {
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	cfg := a.Config()
	host, _ := os.Hostname()
	p := c.newProgress()
	s, err := r.Backup(c.ctx, repo.BackupOptions{
		Sources: cfg.Sources, Excludes: cfg.Excludes, NoDefaultExcludes: cfg.NoDefaultExcludes,
		IncludeCloudFiles: cfg.IncludeCloudFiles, ForceRehash: force, DryRun: true, Host: host,
		Progress: p.update,
		OnError: func(path string, err error) {
			p.clear()
			c.note("Cannot read %s: %s", escape(path), escape(err.Error()))
		},
	})
	p.clear()
	if err != nil {
		return err
	}
	if asJSON {
		if err := c.printJSON(s); err != nil {
			return err
		}
	} else {
		c.say("Dry run: nothing was uploaded.")
		c.describeSnapshot(s)
	}
	if s.Partial() {
		return exitStatus{code: exitPartial}
	}
	return nil
}

func (c *cli) restore(f *flags, args []string) error {
	snapshot := f.String("snapshot", "latest", "the backup `id` to restore from")
	to := f.String("to", "", "restore into this `folder`")
	inPlace := f.Bool("in-place", false, "restore to the original locations")
	overwrite := f.String("overwrite", repo.OverwriteNever, "what to do with existing files: never, changed or always")
	from := f.String("from-copy", "", "restore out of the copy with this `name`")
	dry := f.Bool("dry-run", false, "show what would be restored without writing")
	yes := f.Bool("yes", false, "do not ask for confirmation")
	asJSON := f.json()
	paths, err := f.parse(args)
	if err != nil {
		return err
	}
	switch {
	case len(paths) == 0:
		return usagef("Name at least one file or folder to restore, or / for everything.")
	case *to != "" && *inPlace:
		return usagef("Use either --to or --in-place, not both.")
	case *overwrite != repo.OverwriteNever && *overwrite != repo.OverwriteChanged && *overwrite != repo.OverwriteAlways:
		return usagef("--overwrite must be never, changed or always, not %q.", *overwrite)
	}
	o := repo.RestoreOptions{SnapshotID: *snapshot, Overwrite: *overwrite, DryRun: *dry}
	for _, p := range paths {
		s, err := c.snapshotPath(p)
		if err != nil {
			return usageError{capitalize(err.Error()) + "."}
		}
		o.Paths = append(o.Paths, s)
	}
	switch {
	case *inPlace:
		if o.Overwrite != repo.OverwriteNever && !o.DryRun && !*yes {
			if !c.inTTY {
				return usagef("Restoring in place would replace existing files. Add --yes to confirm.")
			}
			ok, err := c.confirm("This replaces files on this computer with the backed up versions. Continue?")
			if err != nil {
				return err
			}
			if !ok {
				return exitStatus{exitError, "Nothing was restored."}
			}
		}
	case *to != "":
		o.Target = c.abs(*to)
	default:
		o.Target = newFolder(c.abs("stowaway-restore-" + time.Now().Format("2006-01-02")))
	}

	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	j, err := c.runJob(a, func() (*app.Job, error) { return a.StartRestoreFrom(*from, o) })
	if err != nil {
		return err
	}
	err = c.report(j, *asJSON)
	switch {
	case o.DryRun:
		c.note("Dry run: nothing was written.")
	case j.State != app.JobDone && j.State != app.JobPartial:
	case o.Target == "":
		c.note("Files were restored to their original locations.")
	default:
		c.note("Files are in %s, each under its original folder path.", escape(o.Target))
	}
	return err
}

// newFolder returns name, or name with a number if it is taken.
func newFolder(name string) string {
	free := name
	for i := 2; ; i++ {
		if _, err := os.Lstat(free); errors.Is(err, os.ErrNotExist) || i > 1000 {
			return free
		}
		free = fmt.Sprintf("%s-%d", name, i)
	}
}

func (c *cli) check(f *flags, args []string) error {
	read := f.Bool("read-data", false, "download and verify all backup data")
	sample := f.String("sample", "", "download and verify a random sample of this `size`, e.g. 256MB")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	o := repo.CheckOptions{ReadData: *read}
	if *sample != "" {
		n, err := parseSize(*sample)
		if err != nil || n <= 0 {
			return usagef("--sample needs a size such as 256MB.")
		}
		o.ReadData, o.SampleBytes = true, n
	}
	return c.jobCommand(*asJSON, func(a *app.App) (*app.Job, error) { return a.StartCheck("user", o) })
}

func (c *cli) prune(f *flags, args []string) error {
	dry := f.Bool("dry-run", false, "show what would be removed without changing anything")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	return c.jobCommand(*asJSON, func(a *app.App) (*app.Job, error) { return a.StartPrune("user", *dry) })
}

func (c *cli) heal(f *flags, args []string) error {
	verify := f.Bool("verify", false, "also download and verify every part")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	return c.jobCommand(*asJSON, func(a *app.App) (*app.Job, error) { return a.StartHeal(*verify) })
}

func (c *cli) jobCommand(asJSON bool, start func(*app.App) (*app.Job, error)) error {
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	j, err := c.runJob(a, func() (*app.Job, error) { return start(a) })
	if err != nil {
		return err
	}
	return c.report(j, asJSON)
}
