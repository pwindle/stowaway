package server

import (
	"context"
	"io"

	"stowaway/internal/app"
	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

// Service is what the server needs from *app.App. ForApp adapts one.
type Service interface {
	Close() error
	Home() string
	Configured() bool
	Config() app.Config
	UpdateConfig(c app.Config) error
	ExportSettings() (*app.SettingsFile, error)
	SuggestedSources() []string
	Recommend(r app.RecommendRequest) (*app.Recommendation, error)
	Scan(ctx context.Context, sources, excludes []string, progress func(repo.Progress)) (*app.ScanResult, error)
	CanScanFast(sources []string) bool
	ForgetFastScan()
	Usage(ctx context.Context, sources, excludes []string, fast bool, progress func(repo.Progress)) (*app.Usage, error)
	HistoryUsage(ctx context.Context) (*repo.HistoryUsage, error)
	PreviewStrip(ctx context.Context, excludes []string) (*app.StripPreview, error)
	StartStrip(excludes []string) (*app.Job, error)
	BackupApps() []app.BackupApp
	BackupAppSettings(id string) (*backupapp.Settings, error)
	BackupAppProgress() app.LogProgress
	BackupAppHistory(ctx context.Context, id string, sources, excludes []string) (*backupapp.History, error)
	TestDestination(ctx context.Context, d app.DestinationInput) (exists bool, err error)
	FindBackup(ctx context.Context, d app.DestinationInput) (exists bool, err error)
	RecoveryKit(ctx context.Context, secrets map[string]map[string]string) (*app.Kit, error)
	Setup(ctx context.Context, r app.SetupRequest) (*app.SetupResult, error)
	UpdateSecrets(ctx context.Context, destination string, secrets map[string]string) error
	Repo(ctx context.Context) (Repository, error)
	Status(ctx context.Context) (*app.Status, error)
	Cost(ctx context.Context) (*app.CostReport, error)
	StartBackup(trigger string, force bool) (*app.Job, error)
	StartRestoreFrom(copy string, o repo.RestoreOptions) (*app.Job, error)
	StartCheck(trigger string, o repo.CheckOptions) (*app.Job, error)
	StartPrune(trigger string, dryRun bool) (*app.Job, error)
	StartHeal(verify bool) (*app.Job, error)
	StartMove(to []app.DestinationInput, r app.Redundancy) (*app.Job, error)
	StartReplace(name string, with app.DestinationInput) (*app.Job, error)
	StartCopy(name string, verify bool) (*app.Job, error)
	AddCopy(ctx context.Context, d app.DestinationInput) error
	RemoveCopy(name string) error
	StartAdopt(name string) (*app.Job, error)
	LetGo(ctx context.Context, name string) error
	DismissAlarm() error
	DismissVanished() error
	PreviewRetention(ctx context.Context, p repo.Policy) (*app.RetentionPreview, error)
	RemovedSnapshots(ctx context.Context) ([]repo.Removed, error)
	RestoreRemoved(ctx context.Context, ids []string) error
	Pin(ctx context.Context, id string, on bool) error
	TestNotify(ctx context.Context, n app.Notify) error
	Jobs() []app.Job
	Job(id string) (*app.Job, bool)
	Wait(ctx context.Context, id string) (*app.Job, error)
	Cancel(id string) error
	Subscribe() (<-chan app.Event, func())
	SetPaused(paused bool) error
	RunSchedule(ctx context.Context) error
	Autostart() (bool, error)
	SetAutostart(enabled bool) error
}

// Repository is the part of *repo.Repo that the server uses.
type Repository interface {
	Snapshots(ctx context.Context) ([]repo.Snapshot, error)
	Snapshot(ctx context.Context, id string) (*repo.Snapshot, error)
	List(ctx context.Context, snapshotID, path string) ([]repo.Entry, error)
	Search(ctx context.Context, snapshotID, query string, limit int) ([]repo.Entry, error)
	Versions(ctx context.Context, path string) ([]repo.FileVersion, error)
	OpenFile(ctx context.Context, snapshotID, path string) (io.ReadSeekCloser, repo.Entry, error)
	Diff(ctx context.Context, oldID, newID string) ([]repo.DiffEntry, error)
	RemoveSnapshots(ctx context.Context, ids []string) error
	Keys(ctx context.Context) ([]repo.KeyInfo, error)
	AddPassphrase(ctx context.Context, label, passphrase string) (repo.KeyInfo, error)
	AddRecoveryKey(ctx context.Context) (key string, k repo.KeyInfo, err error)
	RemoveKey(ctx context.Context, id string) error
}

var _ Repository = (*repo.Repo)(nil)

type appService struct{ *app.App }

// ForApp adapts an *app.App to Service.
func ForApp(a *app.App) Service { return appService{a} }

func (s appService) Repo(ctx context.Context) (Repository, error) {
	r, err := s.App.Repo(ctx)
	if err != nil {
		return nil, err // not a nil *repo.Repo inside a non-nil interface
	}
	return r, nil
}
