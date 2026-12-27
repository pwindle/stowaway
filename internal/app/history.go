package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"stowaway/internal/backblaze"
	"stowaway/internal/backupapp"
	"stowaway/internal/duplicati"
	"stowaway/internal/filehistory"
	"stowaway/internal/repo"
)

// HistoryChoice is a way to keep old versions of files.
type HistoryChoice struct {
	ID     string      `json:"id"`
	Name   string      `json:"name"`
	Help   string      `json:"help"`
	Policy repo.Policy `json:"policy"`
	// ExtraPercent guesses how much storage the old versions take after two
	// years, compared with the current files. Nobody can know beforehand how
	// much somebody's files change.
	ExtraPercent int `json:"extra_percent"`
}

const (
	day = 24 * time.Hour
	// DefaultHistory is the ID of the choice used unless told otherwise.
	DefaultHistory = "long"
	// KeepHistory is the ID of the choice that deletes nothing. A computer that
	// connects to an existing backup starts with it: a shorter history would
	// also thin out what other computers, or this one earlier, wanted to keep.
	KeepHistory = "forever"
)

// HistoryChoices lists the usual choices, cheapest first.
func HistoryChoices() []HistoryChoice {
	return []HistoryChoice{
		{"none", "Only the newest version",
			"The cheapest. A file that was deleted or damaged is gone for good after the next backup.",
			repo.Policy{Last: 1}, 0},
		{"month", "30 days",
			"Every version from the last 30 days, like the standard setting of Backblaze.",
			repo.Policy{Within: 30 * day}, 15},
		{"year", "1 year",
			"Every version from the last 2 days, then one a day for a month and one a week for a year.",
			repo.Policy{Within: 2 * day, Daily: 30, Weekly: 52}, 45},
		{DefaultHistory, "Long term",
			"Every version from the last 2 days, one a day for a month, one a week for 3 months, one a month for 2 years, then one a year for 10 years.",
			repo.DefaultPolicy, 50},
		{KeepHistory, "Everything, forever",
			"Nothing is ever deleted, so the backup keeps growing.",
			repo.Policy{}, 120},
	}
}

func historyPolicy(id string) (repo.Policy, error) {
	var ids []string
	for _, c := range HistoryChoices() {
		if c.ID == id {
			return c.Policy, nil
		}
		ids = append(ids, c.ID)
	}
	return repo.Policy{}, fmt.Errorf("there is no history choice %q; the choices are %s", id, strings.Join(ids, ", "))
}

// usageLeast is the size from which a folder is listed by itself.
const usageLeast = 1e9

// Usage measures what takes the space in sources, to decide what to leave out.
// With fast it reads the file tables of the drives, for which Windows asks the
// user. If that does not work, it takes the slow way and says why.
func (a *App) Usage(ctx context.Context, sources, excludes []string, fast bool, progress func(repo.Progress)) (*Usage, error) {
	if err := validateSources(sources); err != nil {
		return nil, err
	}
	cfg := a.Config()
	tables, problem := a.fast.get(ctx, sources, fast)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	u, err := repo.MeasureUsage(ctx, repo.BackupOptions{
		Tables:            tables,
		Sources:           sources,
		Excludes:          append(append([]string{}, excludes...), a.ownExcludes(cfg.places())...),
		NoDefaultExcludes: cfg.NoDefaultExcludes,
		IncludeCloudFiles: cfg.IncludeCloudFiles,
		Progress:          progress,
	}, usageLeast)
	if err != nil {
		return nil, err
	}
	u.Folders = u.Folders[:min(len(u.Folders), 100)]
	u.Suggestions = u.Suggestions[:min(len(u.Suggestions), 50)]
	u.Restless = u.Restless[:min(len(u.Restless), 20)]
	out := a.priceUsage(u)
	out.Fast = tables != nil
	if problem != nil {
		out.FastError = problem.Error()
	}
	return out, nil
}

// BackupApp is another backup program on this computer whose settings and
// records Stowaway can read.
type BackupApp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Logs bool   `json:"logs"` // it has records that show how often files change
	// Hint says what to do so that there are records, if anything helps.
	Hint string `json:"hint,omitempty"`
}

// The programs that Stowaway can read.
const (
	Backblaze   = "backblaze"
	FileHistory = "file-history"
	Duplicati   = "duplicati"
)

type historyReader func(ctx context.Context, excluded func(string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error)

type otherApp struct {
	id, name string
	settings func(exists func(string) bool) (*backupapp.Settings, error)
	logs     func() (ok bool, hint string)
	history  historyReader
}

// otherApps lists the programs that could be here. Only their settings and
// records are read, never what they know about accounts.
func (a *App) otherApps() []otherApp {
	return []otherApp{
		{Backblaze, "Backblaze",
			func(exists func(string) bool) (*backupapp.Settings, error) {
				return backblaze.Load(a.otherDirs.backblaze, exists)
			},
			func() (bool, string) { return backblaze.HasHistory(a.otherDirs.backblaze), "" },
			func(ctx context.Context, excluded func(string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error) {
				return backblaze.ReadHistory(ctx, a.otherDirs.backblaze, excluded, policies, now, progress)
			}},
		{FileHistory, "File History",
			func(exists func(string) bool) (*backupapp.Settings, error) {
				return filehistory.Load(a.otherDirs.fileHistory, exists)
			},
			func() (bool, string) {
				_, err := filehistory.Store(a.otherDirs.fileHistory)
				if errors.Is(err, filehistory.ErrNoDrive) {
					return false, "Its versions are on a drive that is not connected. Connect it and open this page again."
				}
				return err == nil, ""
			},
			func(ctx context.Context, excluded func(string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error) {
				return filehistory.ReadHistory(ctx, a.otherDirs.fileHistory, excluded, policies, now, progress)
			}},
		{Duplicati, "Duplicati",
			func(exists func(string) bool) (*backupapp.Settings, error) {
				return duplicati.Load(a.otherDirs.duplicati, exists)
			},
			func() (bool, string) { return duplicati.HasHistory(a.otherDirs.duplicati), "" },
			func(ctx context.Context, excluded func(string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error) {
				return duplicati.ReadHistory(ctx, a.otherDirs.duplicati, excluded, policies, now, progress)
			}},
	}
}

func (a *App) otherApp(id string) (otherApp, error) {
	for _, o := range a.otherApps() {
		if o.id == id {
			return o, nil
		}
	}
	return otherApp{}, fmt.Errorf("backup app %q: %w", id, repo.ErrNotFound)
}

// BackupApps lists the ones found here.
func (a *App) BackupApps() []BackupApp {
	var out []BackupApp
	for _, o := range a.otherApps() {
		if _, err := o.settings(isThere); err == nil {
			ok, hint := o.logs()
			out = append(out, BackupApp{o.id, o.name, ok, hint})
		}
	}
	return out
}

func isThere(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// BackupAppSettings reads what one of the programs backs up, or returns an
// error that is backupapp.ErrNotFound if it is not here.
func (a *App) BackupAppSettings(id string) (*backupapp.Settings, error) {
	o, err := a.otherApp(id)
	if err != nil {
		return nil, err
	}
	return o.settings(isThere)
}

// LogProgress says how much of the records BackupAppHistory has read, in bytes.
// The total is 0 if it is not known.
type LogProgress struct {
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
}

func (a *App) BackupAppProgress() LogProgress {
	if p := a.logsRead.Load(); p != nil {
		return *p
	}
	return LogProgress{}
}

// BackupAppHistory measures with the records of one of the programs how much
// each of the HistoryChoices would add for the files in sources that excludes
// leave. It may take minutes.
func (a *App) BackupAppHistory(ctx context.Context, id string, sources, excludes []string) (*backupapp.History, error) {
	o, err := a.otherApp(id)
	if err != nil {
		return nil, err
	}
	skip, err := repo.NewMatcher(repo.BackupOptions{Sources: sources, Excludes: excludes})
	if err != nil {
		return nil, err
	}
	var policies []repo.Policy
	for _, c := range HistoryChoices() {
		policies = append(policies, c.Policy)
	}
	defer a.logsRead.Store(nil)
	return o.history(ctx, skip, policies, a.now(), func(done, total int64) {
		a.logsRead.Store(&LogProgress{done, total})
	})
}
