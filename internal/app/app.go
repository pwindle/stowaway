package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"stowaway/internal/backblaze"
	"stowaway/internal/crypto"
	"stowaway/internal/duplicati"
	"stowaway/internal/filehistory"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

var (
	// ErrNotConfigured means Setup has not been done.
	ErrNotConfigured = errors.New("Stowaway is not set up on this computer yet")
	// ErrBusy means another job is running.
	ErrBusy = errors.New("another job is already running")
)

// App is Stowaway on one computer. It is safe for concurrent use.
type App struct {
	home string

	mu         sync.Mutex // guards the fields down to closed
	cfg        Config
	configured bool
	raw        string // config.json as last read
	current    *running
	recent     map[string]Job // finished in this process, with typed results
	subs       map[chan Event]struct{}
	down       map[string]string // destination name -> why it last failed
	behind     map[string]bool   // destinations already recorded as lacking data
	closed     bool

	jobs    sync.WaitGroup
	repoMu  sync.Mutex // serialises opening the repository
	open    *openRepo
	standIn *openRepo   // a copy, used for reading while the main backup cannot be reached
	retired []*openRepo // replaced, but maybe still being read

	secrets *secretStore
	clock   clock
	auto    autostarter
	onAC    func() bool
	up      *storage.Limiter
	downLim *storage.Limiter
	kdf     crypto.KDF // zero: crypto.DefaultKDF
	sched   scheduler
	// scheduling is set while this process runs the schedule.
	scheduling atomic.Bool
	desktop    func(ctx context.Context, title, text string) error

	fast fastTables

	logsRead  atomic.Pointer[LogProgress]
	otherDirs otherDirs
}

// DefaultHome is $STOWAWAY_HOME, or a directory of the user's.
func DefaultHome() (string, error) {
	if h := os.Getenv("STOWAWAY_HOME"); h != "" {
		return filepath.Abs(h)
	}
	return standardHome()
}

// standardHome is where the settings are unless told otherwise.
func standardHome() (string, error) {
	where := os.UserConfigDir
	if runtime.GOOS == "windows" {
		// The other one roams between computers, but this computer's key and
		// its cache must not.
		where = os.UserCacheDir
	}
	dir, err := where()
	if err != nil {
		return "", fmt.Errorf("no place to keep settings (set STOWAWAY_HOME): %w", err)
	}
	return filepath.Join(dir, "stowaway"), nil
}

// Open loads the configuration in home ("" means DefaultHome). A missing
// configuration is not an error.
func Open(home string) (*App, error) {
	var err error
	if home == "" {
		home, err = DefaultHome()
	} else {
		home, err = filepath.Abs(home)
	}
	if err != nil {
		return nil, err
	}
	if err := makePrivateDir(home); err != nil {
		return nil, err
	}
	a := &App{
		home:    home,
		recent:  map[string]Job{},
		subs:    map[chan Event]struct{}{},
		down:    map[string]string{},
		behind:  map[string]bool{},
		secrets: newSecretStore(home),
		clock:   systemClock{},
		auto:    systemAutostart(),
		onAC:    onACPower,
		desktop: desktopNotify,
		up:      storage.NewLimiter(0),
		downLim: storage.NewLimiter(0),

		otherDirs: otherDirs{backblaze.DefaultDir(), filehistory.DefaultDir(), duplicati.DefaultDirs()},
	}
	sweepTemps(home)
	if err := a.reload(); err != nil {
		return nil, err
	}
	return a, nil
}

// Close cancels the running job, waits for it, and releases the repository.
func (a *App) Close() error {
	a.mu.Lock()
	a.closed = true
	cur := a.current
	a.mu.Unlock()
	if cur != nil {
		cur.cancel()
	}
	a.jobs.Wait()
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	var errs []error
	for _, o := range append(a.retired, a.open, a.standIn) {
		errs = append(errs, o.close())
	}
	a.retired, a.open, a.standIn = nil, nil, nil
	return errors.Join(errs...)
}

// Home is the directory holding settings and state.
func (a *App) Home() string { return a.home }

// Configured reports whether Setup has been done.
func (a *App) Configured() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.configured
}

// Config returns a copy of the configuration (the defaults before Setup).
func (a *App) Config() Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.clone()
}

// config is the up to date configuration of a computer that has been set up.
func (a *App) config() (Config, error) {
	if err := a.reload(); err != nil {
		return Config{}, err
	}
	if !a.Configured() {
		return Config{}, ErrNotConfigured
	}
	return a.Config(), nil
}

// Scan measures what a backup of sources would read.
func (a *App) Scan(ctx context.Context, sources, excludes []string, progress func(repo.Progress)) (*ScanResult, error) {
	if err := validateSources(sources); err != nil {
		return nil, err
	}
	cfg := a.Config()
	st, err := repo.Scan(ctx, repo.BackupOptions{
		Sources:           sources,
		Excludes:          append(append([]string{}, excludes...), a.ownExcludes(cfg.places())...),
		NoDefaultExcludes: cfg.NoDefaultExcludes,
		IncludeCloudFiles: cfg.IncludeCloudFiles,
		Progress:          progress,
	})
	if err != nil {
		return nil, err
	}
	return &ScanResult{*st}, nil
}

// ownExcludes keeps Stowaway from backing up its cache, its secrets, and a
// destination folder that happens to lie inside a source.
func (a *App) ownExcludes(dests []Destination) []string {
	paths := []string{filepath.Join(a.home, "cache"), filepath.Join(a.home, secretsFile)}
	for _, d := range dests {
		if d.Type == "local" && d.Params["path"] != "" {
			paths = append(paths, d.Params["path"])
		}
	}
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = excludeLiteral(p)
	}
	return out
}

// excludeLiteral is the exclude pattern for one path. * and ? cannot be
// escaped, but a ? also matches itself.
func excludeLiteral(path string) string { return strings.ReplaceAll(path, "*", "?") }

// Subscribe delivers events until the returned function is called. Slow readers lose events.
func (a *App) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	a.mu.Lock()
	a.subs[ch] = struct{}{}
	a.mu.Unlock()
	return ch, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if _, ok := a.subs[ch]; ok {
			delete(a.subs, ch)
			close(ch)
		}
	}
}

func (a *App) emit(e Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

func (a *App) logf(format string, args ...any) {
	a.emit(Event{Type: "log", Data: fmt.Sprintf(format, args...)})
}

func (a *App) emitStatus() {
	a.mu.Lock()
	n := len(a.subs)
	a.mu.Unlock()
	if n == 0 {
		return
	}
	if s, err := a.Status(context.Background()); err == nil {
		a.emit(Event{Type: "status", Data: *s})
	}
}

// otherDirs is where other backup programs keep their data, empty where there
// can be none.
type otherDirs struct {
	backblaze, fileHistory string
	duplicati              []string
}
