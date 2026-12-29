package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"stowaway/internal/repo"
	"stowaway/internal/storage"
	"stowaway/internal/storage/spread"
)

// openRepo is an unlocked repository and the storage under it.
type openRepo struct {
	r         *repo.Repo
	s         *stack
	tee       *tee   // nil for a copy
	key       string // the settings it was opened with
	refreshed time.Time
}

func (o *openRepo) close() error {
	if o == nil {
		return nil
	}
	return errors.Join(o.r.Close(), o.s.backend.Close())
}

// stack is the storage of one configuration: backend, retries, redundancy,
// limits, and traffic counting, in that order from the bottom.
type stack struct {
	backend storage.Backend
	spread  *spread.Spread // nil for a single destination
	traffic *storage.Stats
	members []member
	down    map[string]string // destinations that could not be opened, and why
}

// member is one destination of a stack.
type member struct {
	name    string
	backend storage.Backend // with retries; a deadBackend if it could not be opened
}

// redacted keeps secrets out of an error message, but keeps the error chain.
type redacted struct {
	msg string
	err error
}

func (e *redacted) Error() string { return e.msg }
func (e *redacted) Unwrap() error { return e.err }

func redact(err error, secrets map[string]string) error {
	if err == nil {
		return nil
	}
	// Longest first, so that a secret containing another is removed whole.
	values := slices.SortedFunc(maps.Values(secrets), func(a, b string) int { return len(b) - len(a) })
	msg := err.Error()
	for _, v := range values {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	if msg == err.Error() {
		return err
	}
	return &redacted{msg, err}
}

// openBackend opens one destination. configured means it has held this backup
// before, so a local folder that vanished must not be created anew.
func openBackend(ctx context.Context, d DestinationInput, configured bool) (storage.Backend, error) {
	params := maps.Clone(d.Params)
	if configured && d.Type == "local" {
		if params == nil {
			params = map[string]string{}
		}
		params["expect_existing"] = "true"
	}
	b, err := storage.Open(ctx, storage.Config{Type: d.Type, Params: params, Secrets: d.Secrets})
	if err != nil {
		return nil, fmt.Errorf("destination %q: %w", d.Name, redact(err, d.Secrets))
	}
	return quiet{b, d.Secrets}, nil
}

// openToRead opens a destination without changing anything there: a folder or
// bucket that is missing, perhaps because of a typing error, is not created.
func openToRead(ctx context.Context, d DestinationInput) (storage.Backend, error) {
	if slices.Contains([]string{"local", "s3", "sftp", "webdav"}, d.Type) {
		d.Params = maps.Clone(d.Params)
		if d.Params == nil {
			d.Params = map[string]string{}
		}
		d.Params["expect_existing"] = "true"
	}
	b, err := openBackend(ctx, d, true)
	if err != nil {
		return nil, err
	}
	return readOnly{b, errRestoreOnly}, nil
}

// deadBackend stands in for a destination of a redundant set that cannot be
// opened, so that the others can still be used.
type deadBackend struct {
	name string
	why  string
}

func (d deadBackend) fail() error                               { return storage.Permanent(errors.New(d.why)) }
func (d deadBackend) Put(context.Context, string, []byte) error { return d.fail() }
func (d deadBackend) Get(context.Context, string, int64, int64) ([]byte, error) {
	return nil, d.fail()
}
func (d deadBackend) Stat(context.Context, string) (storage.Info, error) {
	return storage.Info{}, d.fail()
}
func (d deadBackend) List(context.Context, string, func(storage.Info) error) error {
	return d.fail()
}
func (d deadBackend) Delete(context.Context, string) error { return d.fail() }
func (d deadBackend) Location() string                     { return d.name + " (unavailable)" }
func (d deadBackend) Close() error                         { return nil }

// reason shortens an error to what is not clear from its context: that it is
// about this destination.
func reason(err error, d Destination) string {
	msg := strings.TrimPrefix(err.Error(), fmt.Sprintf("destination %q: ", d.Name))
	return strings.TrimPrefix(msg, d.Type+": ")
}

// stackOptions says how to open the destinations.
type stackOptions struct {
	strict bool // every one must open; otherwise up to Parity may be missing
	read   bool // see openToRead
	// fresh reports whether a destination may be new, so that a missing folder
	// is created. Otherwise it is a drive that is not plugged in.
	fresh func(name string) bool
}

func anyDestination(string) bool { return true }
func noDestination(string) bool  { return false }

func (a *App) buildStack(ctx context.Context, dests []DestinationInput, r Redundancy, opts stackOptions) (*stack, error) {
	s := &stack{traffic: &storage.Stats{}, down: map[string]string{}}
	closeAll := func() {
		for _, m := range s.members {
			m.backend.Close()
		}
	}
	for _, d := range dests {
		var b storage.Backend
		var err error
		if opts.read {
			b, err = openToRead(ctx, d)
		} else {
			b, err = openBackend(ctx, d, !opts.fresh(d.Name))
		}
		if err != nil {
			if opts.strict || len(dests) == 1 || len(s.down) >= r.Parity || ctx.Err() != nil {
				closeAll()
				return nil, err
			}
			s.down[d.Name] = reason(err, d.Destination)
			s.members = append(s.members, member{d.Name, deadBackend{d.Name, s.down[d.Name]}})
			continue
		}
		s.members = append(s.members, member{d.Name, storage.WithRetry(b, storage.RetryOptions{
			OnRetry: func(op, key string, attempt int, err error) {
				a.logf("%s: %s failed, trying again: %v", d.Name, op, redact(err, d.Secrets))
			},
		})})
	}
	b := s.members[0].backend
	if len(dests) > 1 {
		var names []string
		var backends []storage.Backend
		for _, m := range s.members {
			names, backends = append(names, m.name), append(backends, m.backend)
		}
		sp, err := spread.New(backends, spread.Options{
			Data: r.Data, Parity: r.Parity, Names: names, ReadPreference: a.byEgressPrice(dests),
			OnDegraded: func(m int, op, _ string, err error) { a.degraded(dests[m].Destination, op, err) },
		})
		if err != nil {
			closeAll()
			return nil, err
		}
		b = sp
		s.spread, _ = sp.(*spread.Spread)
	}
	if opts.read {
		b = readOnly{b, errRestoreOnly} // before a spread tries every destination
	}
	s.backend = storage.WithStats(storage.WithLimits(b, a.up, a.downLim), s.traffic)
	return s, nil
}

// byEgressPrice orders members so that reads come from the cheapest ones.
func (a *App) byEgressPrice(dests []DestinationInput) []int {
	cat, _ := a.catalog()
	price := func(d DestinationInput) float64 {
		if cat != nil {
			if p, ok := cat.Plan(d.PlanID); ok {
				if p.UnlimitedFreeEgress {
					return 0
				}
				return p.EgressUSDPerGB
			}
		}
		if d.Type == "local" {
			return 0
		}
		return 0.05 // unknown: assume it costs something
	}
	order := make([]int, len(dests))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int {
		switch x, y := price(dests[i]), price(dests[j]); {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	})
	return order
}

// loadSecrets fills in the stored secrets of each destination. A destination
// whose secrets cannot be read is returned without them and will fail to open.
func (a *App) loadSecrets(cfg Config) ([]DestinationInput, error) {
	var errs []error
	out := make([]DestinationInput, len(cfg.Destinations))
	for i, d := range cfg.Destinations {
		out[i] = DestinationInput{Destination: d, Secrets: map[string]string{}}
		for _, k := range d.SecretKeys {
			v, err := a.secrets.Get(secretUser(cfg.SecretRef, d.Name, k))
			if err != nil {
				errs = append(errs, fmt.Errorf("destination %q: %w", d.Name, err))
				continue
			}
			out[i].Secrets[k] = v
		}
	}
	return out, errors.Join(errs...)
}

func (a *App) cacheDir(repoID string) string { return filepath.Join(a.home, "cache", repoID) }

// openConfig opens the repository described by cfg.
func (a *App) openConfig(ctx context.Context, cfg Config) (*openRepo, error) {
	dests, secretErr := a.loadSecrets(cfg)
	if secretErr != nil && len(dests) == 1 {
		return nil, secretErr
	}
	device, err := a.secrets.Get(secretUser(cfg.SecretRef, deviceName, deviceSecret))
	if err != nil {
		return nil, fmt.Errorf("the key of this computer is missing; run setup again: %w", err)
	}
	s, err := a.buildStack(ctx, dests, cfg.Redundancy, stackOptions{fresh: noDestination, read: cfg.RestoreOnly})
	if err != nil {
		return nil, err
	}
	t := &tee{Backend: s.backend, app: a}
	r, err := repo.Open(ctx, t, repo.OpenOptions{
		Unlock:    repo.Unlock{DeviceSecret: device},
		CacheDir:  a.cacheDir(cfg.RepoID),
		OnWarning: func(msg string) { a.logf("%s", msg) },
		OnVanish:  a.onVanish,
		ReadOnly:  cfg.RestoreOnly,
	})
	if err != nil {
		s.backend.Close()
		return nil, err
	}
	o := &openRepo{r: r, s: s, tee: t, refreshed: time.Now()}
	if cfg.RepoID != "" && r.ID() != cfg.RepoID {
		o.close()
		return nil, errors.New("the destination holds a different backup than this computer was set up with")
	}
	return o, nil
}

func storageKey(cfg Config) string {
	b, _ := json.Marshal([]any{cfg.Destinations, cfg.Redundancy, cfg.SecretRef, cfg.RepoID, cfg.Copies})
	return string(b)
}

// Repo opens the configured repository, or returns the one already open. If it
// cannot be reached, a copy takes its place, which can only be read.
func (a *App) Repo(ctx context.Context) (*repo.Repo, error) {
	a.repoMu.Lock()
	if s := a.standIn; s != nil && time.Since(s.refreshed) < time.Minute {
		a.repoMu.Unlock()
		return s.r, nil // do not wait for the main backup every time
	}
	a.repoMu.Unlock()
	o, err := a.openCurrent(ctx)
	if err == nil {
		return o.r, nil
	}
	cfg := a.Config()
	if len(cfg.Copies) == 0 || ctx.Err() != nil {
		return nil, err
	}
	c, name, cerr := a.openFromCopy(ctx, cfg, "")
	if cerr != nil {
		a.logf("%v", cerr)
		return nil, err
	}
	a.logf("reading from the copy %q, as the backup cannot be reached: %v", name, err)
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	if a.standIn != nil {
		a.retired = append(a.retired, a.standIn)
	}
	a.standIn = c
	return c.r, nil
}

func (a *App) openCurrent(ctx context.Context) (*openRepo, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	key := storageKey(cfg)
	if o := a.open; o != nil && o.key == key {
		// Show what the command line tool or another computer added meanwhile.
		if time.Since(o.refreshed) > time.Minute {
			if err := o.r.Refresh(ctx); err == nil {
				o.refreshed = time.Now()
			}
		}
		return o, nil
	}
	a.retireLocked()
	o, err := a.openConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	o.key = key
	a.open = o
	return o, nil
}

// retire drops the open repository, so that the next use opens it afresh.
func (a *App) retire() {
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	a.retireLocked()
}

// retireLocked keeps what was open last for readers still using it.
func (a *App) retireLocked() {
	var last []*openRepo
	for _, o := range []*openRepo{a.open, a.standIn} {
		if o != nil {
			last = append(last, o)
		}
	}
	if len(last) == 0 {
		return
	}
	for _, o := range a.retired {
		o.close()
	}
	a.retired, a.open, a.standIn = last, nil, nil
}
