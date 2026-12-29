package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

var mtime = time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)

type fake struct {
	from        string // the copy named last
	noBackblaze bool
	mu          sync.Mutex
	calls       []string
	err         error // returned by everything that can fail
	cfg         app.Config
	rp          *fakeRepo
	keys        []repo.KeyInfo
	events      chan app.Event
	subscribers int
	restore     repo.RestoreOptions
	check       repo.CheckOptions
	setup       app.SetupRequest
	replaced    string
	notify      app.Notify
}

func newFake() *fake {
	f := &fake{events: make(chan app.Event, 8)}
	f.cfg.Destinations = []app.Destination{{Name: "hetzner", Type: "s3"}}
	f.rp = &fakeRepo{f: f, files: map[string]string{
		"/C/docs/a.txt":     "0123456789",
		"/C/docs/sub/b.txt": "bee",
		"/C/other.txt":      "other",
	}}
	return f
}

func (f *fake) call(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	return f.err
}

func (f *fake) called(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, name)
}

func (f *fake) subs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscribers
}

func (f *fake) job(kind string) (*app.Job, error) {
	if err := f.call("start " + kind); err != nil {
		return nil, err
	}
	return &app.Job{ID: "j1", Kind: kind, State: app.JobRunning}, nil
}

func (f *fake) Close() error               { return nil }
func (f *fake) Home() string               { return "" }
func (f *fake) Configured() bool           { return true }
func (f *fake) Config() app.Config         { return f.cfg }
func (f *fake) SuggestedSources() []string { return []string{"/home/x"} }
func (f *fake) UpdateConfig(c app.Config) error {
	f.cfg.Sources = c.Sources
	return f.call("UpdateConfig")
}
func (f *fake) Recommend(r app.RecommendRequest) (*app.Recommendation, error) {
	return &app.Recommendation{SizeGB: r.SizeGB}, f.call("Recommend")
}
func (f *fake) Scan(context.Context, []string, []string, func(repo.Progress)) (*app.ScanResult, error) {
	return &app.ScanResult{}, f.call("Scan")
}
func (f *fake) TestDestination(context.Context, app.DestinationInput) (bool, error) {
	return true, f.call("TestDestination")
}
func (f *fake) Setup(_ context.Context, r app.SetupRequest) (*app.SetupResult, error) {
	f.setup = r
	return &app.SetupResult{RepoID: "r1"}, f.call("Setup")
}
func (f *fake) UpdateSecrets(context.Context, string, map[string]string) error {
	return f.call("UpdateSecrets")
}
func (f *fake) Repo(context.Context) (Repository, error) { return f.rp, f.call("Repo") }
func (f *fake) Status(context.Context) (*app.Status, error) {
	return &app.Status{Version: "test"}, f.call("Status")
}
func (f *fake) Cost(context.Context) (*app.CostReport, error) {
	return &app.CostReport{}, f.call("Cost")
}
func (f *fake) StartBackup(string, bool) (*app.Job, error) { return f.job("backup") }
func (f *fake) StartRestoreFrom(from string, o repo.RestoreOptions) (*app.Job, error) {
	f.from = from
	f.restore = o
	return f.job("restore")
}
func (f *fake) StartCheck(_ string, o repo.CheckOptions) (*app.Job, error) {
	f.check = o
	return f.job("check")
}
func (f *fake) StartPrune(string, bool) (*app.Job, error) { return f.job("prune") }
func (f *fake) StartHeal(bool) (*app.Job, error)          { return f.job("heal") }
func (f *fake) StartMove([]app.DestinationInput, app.Redundancy) (*app.Job, error) {
	return f.job("move")
}
func (f *fake) StartReplace(name string, _ app.DestinationInput) (*app.Job, error) {
	f.replaced = name
	return f.job("replace")
}
func (f *fake) DismissAlarm() error    { return f.call("DismissAlarm") }
func (f *fake) DismissVanished() error { return f.call("DismissVanished") }
func (f *fake) StartAdopt(name string) (*app.Job, error) {
	return f.job("adopt " + name)
}
func (f *fake) LetGo(_ context.Context, name string) error { return f.call("LetGo " + name) }
func (f *fake) PreviewRetention(_ context.Context, p repo.Policy) (*app.RetentionPreview, error) {
	return &app.RetentionPreview{Keep: p.Last}, f.call("PreviewRetention")
}
func (f *fake) RemovedSnapshots(context.Context) ([]repo.Removed, error) {
	return nil, f.call("RemovedSnapshots")
}
func (f *fake) RestoreRemoved(_ context.Context, ids []string) error {
	return f.call("RestoreRemoved " + strings.Join(ids, " "))
}
func (f *fake) Pin(_ context.Context, id string, on bool) error {
	return f.call(fmt.Sprintf("Pin %s %v", id, on))
}
func (f *fake) FindBackup(_ context.Context, d app.DestinationInput) (bool, error) {
	return true, f.call("FindBackup " + d.Name)
}
func (f *fake) RecoveryKit(_ context.Context, secrets map[string]map[string]string) (*app.Kit, error) {
	return &app.Kit{Code: "code"}, f.call(fmt.Sprintf("RecoveryKit %d", len(secrets)))
}
func (f *fake) CanScanFast([]string) bool { return true }

func (f *fake) ForgetFastScan() {}

func (f *fake) ExportSettings() (*app.SettingsFile, error) {
	return &app.SettingsFile{Format: "stowaway-settings", FormatVersion: 1, Settings: f.cfg}, f.err
}
func (f *fake) Usage(_ context.Context, _, _ []string, fast bool, _ func(repo.Progress)) (*app.Usage, error) {
	return &app.Usage{Usage: &repo.Usage{Groups: []repo.GroupUsage{}, Folders: []repo.FolderUsage{}}}, f.call("Usage")
}
func (f *fake) HistoryUsage(context.Context) (*repo.HistoryUsage, error) {
	return &repo.HistoryUsage{OldBytes: 7}, f.call("HistoryUsage")
}
func (f *fake) PreviewStrip(_ context.Context, excludes []string) (*app.StripPreview, error) {
	return &app.StripPreview{UndoDays: 7}, f.call("PreviewStrip " + strings.Join(excludes, " "))
}
func (f *fake) StartStrip(excludes []string) (*app.Job, error) {
	return f.job("strip " + strings.Join(excludes, " "))
}
func (f *fake) BackupApps() []app.BackupApp {
	if f.noBackblaze {
		return nil
	}
	return []app.BackupApp{{ID: "backblaze", Name: "Backblaze", Logs: true}}
}
func (f *fake) BackupAppProgress() app.LogProgress { return app.LogProgress{Done: 1, Total: 2} }
func (f *fake) BackupAppSettings(string) (*backupapp.Settings, error) {
	if f.noBackblaze {
		return nil, backupapp.ErrNotFound
	}
	return &backupapp.Settings{Sources: []string{`C:\`}}, nil
}
func (f *fake) BackupAppHistory(_ context.Context, id string, sources, excludes []string) (*backupapp.History, error) {
	return &backupapp.History{OldVersions: []int64{1}}, f.call("BackupAppHistory " + id + " " + strings.Join(append(sources, excludes...), " "))
}
func (f *fake) StartCopy(name string, verify bool) (*app.Job, error) {
	f.from = name
	return f.job("copy")
}
func (f *fake) AddCopy(context.Context, app.DestinationInput) error { return f.call("AddCopy") }
func (f *fake) RemoveCopy(name string) error {
	f.from = name
	return f.call("RemoveCopy")
}
func (f *fake) TestNotify(_ context.Context, n app.Notify) error {
	f.notify = n
	return f.call("TestNotify")
}
func (f *fake) Jobs() []app.Job { return nil }
func (f *fake) Job(id string) (*app.Job, bool) {
	return &app.Job{ID: id}, id == "j1"
}
func (f *fake) Wait(context.Context, string) (*app.Job, error) { return nil, f.call("Wait") }
func (f *fake) Cancel(string) error                            { return f.call("Cancel") }
func (f *fake) Subscribe() (<-chan app.Event, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribers++
	return f.events, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.subscribers--
	}
}
func (f *fake) SetPaused(bool) error              { return f.call("SetPaused") }
func (f *fake) RunSchedule(context.Context) error { return nil }
func (f *fake) Autostart() (bool, error)          { return true, f.call("Autostart") }
func (f *fake) SetAutostart(bool) error           { return f.call("SetAutostart") }

type fakeRepo struct {
	f       *fake
	files   map[string]string // path to content
	listing []repo.Entry      // if set, the content of "/"
	openErr error
}

func (r *fakeRepo) Snapshots(context.Context) ([]repo.Snapshot, error) {
	return []repo.Snapshot{{ID: "abcdef123456"}}, r.f.call("Snapshots")
}
func (r *fakeRepo) Snapshot(_ context.Context, id string) (*repo.Snapshot, error) {
	if !strings.HasPrefix("abcdef123456", id) && id != "latest" {
		return nil, repo.ErrNotFound
	}
	return &repo.Snapshot{ID: "abcdef123456"}, r.f.call("Snapshot")
}
func (r *fakeRepo) List(_ context.Context, _, dir string) ([]repo.Entry, error) {
	if dir == "/" && r.listing != nil {
		return r.listing, nil
	}
	seen := map[string]repo.Entry{}
	for p, c := range r.files {
		rest, ok := strings.CutPrefix(p, strings.TrimSuffix(dir, "/")+"/")
		if !ok {
			continue
		}
		name, _, isDir := strings.Cut(rest, "/")
		e := repo.Entry{Name: name, Path: path.Join(dir, name), Type: repo.TypeFile, Size: int64(len(c)), ModTime: mtime}
		if isDir {
			e.Type, e.Size = repo.TypeDir, 0
		}
		seen[name] = e
	}
	if len(seen) == 0 {
		return nil, repo.ErrNotFound
	}
	var out []repo.Entry
	for _, e := range seen {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b repo.Entry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
func (r *fakeRepo) Search(context.Context, string, string, int) ([]repo.Entry, error) {
	return nil, r.f.call("Search")
}
func (r *fakeRepo) Versions(context.Context, string) ([]repo.FileVersion, error) {
	return nil, r.f.call("Versions")
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

func (r *fakeRepo) OpenFile(_ context.Context, _, p string) (io.ReadSeekCloser, repo.Entry, error) {
	if r.openErr != nil {
		return nil, repo.Entry{}, r.openErr
	}
	c, ok := r.files[p]
	if !ok {
		return nil, repo.Entry{}, fs.ErrNotExist
	}
	return nopCloser{bytes.NewReader([]byte(c))}, repo.Entry{Name: path.Base(p), Path: p, Type: repo.TypeFile, ModTime: mtime}, nil
}
func (r *fakeRepo) Diff(context.Context, string, string) ([]repo.DiffEntry, error) {
	return nil, r.f.call("Diff")
}
func (r *fakeRepo) RemoveSnapshots(context.Context, []string) error {
	return r.f.call("RemoveSnapshots")
}
func (r *fakeRepo) Keys(context.Context) ([]repo.KeyInfo, error) { return r.f.keys, r.f.call("Keys") }
func (r *fakeRepo) AddPassphrase(_ context.Context, label, _ string) (repo.KeyInfo, error) {
	return repo.KeyInfo{ID: "k1", Label: label}, r.f.call("AddPassphrase")
}
func (r *fakeRepo) AddRecoveryKey(context.Context) (string, repo.KeyInfo, error) {
	return "REC-KEY", repo.KeyInfo{ID: "k2"}, r.f.call("AddRecoveryKey")
}
func (r *fakeRepo) RemoveKey(context.Context, string) error { return r.f.call("RemoveKey") }
