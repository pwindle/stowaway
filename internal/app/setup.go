package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"stowaway/internal/crypto"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
	"stowaway/internal/storage/spread"
)

// normalize separates secrets from settings, so that no secret can end up in
// the configuration file, and makes local paths absolute.
func normalize(d DestinationInput) (DestinationInput, error) {
	d.Name = strings.TrimSpace(d.Name)
	params, secrets := maps.Clone(d.Params), maps.Clone(d.Secrets)
	if params == nil {
		params = map[string]string{}
	}
	if secrets == nil {
		secrets = map[string]string{}
	}
	if t, ok := storage.Lookup(d.Type); ok {
		for _, f := range t.Fields {
			if v, ok := params[f.Key]; ok && f.Secret {
				if v != "" {
					secrets[f.Key] = v
				}
				delete(params, f.Key)
			}
		}
	}
	maps.DeleteFunc(secrets, func(_, v string) bool { return v == "" })
	takeLogin(d.Type, params, secrets)
	if p := params["path"]; d.Type == "local" && p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return d, err
		}
		params["path"] = abs
	}
	delete(params, "expect_existing")
	d.Params, d.Secrets = params, secrets
	d.SecretKeys = slices.Sorted(maps.Keys(secrets))
	return d, nil
}

// takeLogin moves the password out of an address such as
// https://name:password@host/ into the secrets.
func takeLogin(typ string, params, secrets map[string]string) {
	t, _ := storage.Lookup(typ)
	for _, f := range t.Fields {
		u, err := url.Parse(strings.TrimSpace(params[f.Key]))
		if err != nil || u.User == nil {
			continue
		}
		password, ok := u.User.Password()
		if !ok || !slices.ContainsFunc(t.Fields, func(f storage.Field) bool { return f.Key == "password" && f.Secret }) {
			continue
		}
		if secrets["password"] == "" && password != "" {
			secrets["password"] = password
		}
		if params["user"] == "" {
			params["user"] = u.User.Username()
		}
		u.User = nil
		params[f.Key] = u.String()
	}
}

// resolve is normalize plus the settings that follow from the pricing plan. In
// particular it requests the storage class that the plan's price is for.
func (a *App) resolve(d DestinationInput) (DestinationInput, error) {
	d, err := normalize(d)
	if err != nil || d.PlanID == "" {
		return d, err
	}
	cat, err := a.catalog()
	if err != nil {
		return d, err
	}
	p, ok := cat.Plan(d.PlanID)
	if !ok || p.Backend != d.Type {
		return d, nil // the plan is only a label for cost reports then
	}
	if p.Unsupported != "" {
		return d, fmt.Errorf("%s %s cannot be used: %s", p.Provider, p.Name, p.Unsupported)
	}
	t, _ := storage.Lookup(d.Type)
	has := func(k string) bool {
		return slices.ContainsFunc(t.Fields, func(f storage.Field) bool { return f.Key == k })
	}
	params, missing, err := p.Configure(has, d.Params)
	if err != nil {
		return d, err
	}
	if len(missing) > 0 {
		return d, fmt.Errorf("%s needs these settings: %s", p.Provider, strings.ReplaceAll(strings.Join(missing, ", "), "_", " "))
	}
	d.Params = params
	return d, nil
}

// probe checks that objects can be written, read back and deleted.
func probe(ctx context.Context, b storage.Backend) error {
	key := "locks/probe-" + crypto.RandomHex(12)
	data := make([]byte, 1024)
	rand.Read(data)
	if err := b.Put(ctx, key, data); err != nil {
		return fmt.Errorf("writing a test object: %w", err)
	}
	got, err := b.Get(ctx, key, 0, -1)
	if err == nil && !bytes.Equal(got, data) {
		err = errors.New("it came back different")
	}
	delErr := b.Delete(ctx, key)
	if err != nil {
		return fmt.Errorf("reading the test object back: %w", err)
	}
	if delErr != nil {
		return fmt.Errorf("deleting the test object: %w", delErr)
	}
	return nil
}

// TestDestination writes, reads back, and deletes a small object. exists says
// whether the destination already holds a Stowaway backup.
func (a *App) TestDestination(ctx context.Context, d DestinationInput) (exists bool, err error) {
	d, err = a.resolve(d)
	if err != nil {
		return false, err
	}
	b, err := openBackend(ctx, d, false)
	if err != nil {
		return false, err
	}
	b = storage.WithRetry(b, storage.RetryOptions{Attempts: 2})
	defer b.Close()
	if err := probe(ctx, b); err != nil {
		return false, fmt.Errorf("destination %q: %w", d.Name, redact(err, d.Secrets))
	}
	exists, err = repo.Exists(ctx, b)
	if err != nil {
		return false, fmt.Errorf("destination %q: %w", d.Name, redact(err, d.Secrets))
	}
	return exists, nil
}

// FindBackup looks for a Stowaway backup without writing anything, so that
// credentials that can only read are enough.
func (a *App) FindBackup(ctx context.Context, d DestinationInput) (exists bool, err error) {
	d, err = a.resolve(d)
	if err != nil {
		return false, err
	}
	b, err := openToRead(ctx, d)
	if err != nil {
		return false, err
	}
	b = storage.WithRetry(b, storage.RetryOptions{Attempts: 2})
	defer b.Close()
	if exists, err = repo.Exists(ctx, b); err != nil {
		return false, fmt.Errorf("destination %q: %w", d.Name, redact(err, d.Secrets))
	}
	return exists, nil
}

// objectsAt lists the repository objects of one destination.
func objectsAt(ctx context.Context, d DestinationInput) (map[string]bool, error) {
	b, err := openBackend(ctx, d, false)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	keys := map[string]bool{}
	err = storage.WithRetry(b, storage.RetryOptions{}).List(ctx, "", func(i storage.Info) error {
		keys[i.Key] = true
		return nil
	})
	return keys, err
}

// removeAdded undoes a failed Init: it deletes the repository objects that were
// not there before.
func removeAdded(ctx context.Context, d DestinationInput, before map[string]bool) error {
	after, err := objectsAt(ctx, d)
	if err != nil {
		return err
	}
	b, err := openBackend(ctx, d, false)
	if err != nil {
		return err
	}
	defer b.Close()
	var errs []error
	for key := range after {
		top, _, _ := strings.Cut(key, "/")
		switch top {
		case "config", "keys", "index", "snapshots", "locks":
			if !before[key] {
				errs = append(errs, b.Delete(ctx, key))
			}
		}
	}
	return errors.Join(errs...)
}

func checkSetup(r *SetupRequest) error {
	if r.Redundancy == (Redundancy{}) && len(r.Destinations) == 1 {
		r.Redundancy = Redundancy{Data: 1}
	}
	dests := make([]Destination, len(r.Destinations))
	for i := range r.Destinations {
		d, err := normalize(r.Destinations[i])
		if err != nil {
			return err
		}
		r.Destinations[i], dests[i] = d, d.Destination
	}
	if err := validateLayout(dests, r.Redundancy); err != nil {
		return err
	}
	if r.RestoreOnly {
		if !r.Existing {
			return errors.New("there is nothing to get back from a new backup")
		}
		r.Sources, r.Excludes, r.Schedule, r.History = nil, nil, Schedule{Mode: ScheduleManual}, KeepHistory
	} else if err := validateSources(r.Sources); err != nil {
		return err
	}
	for _, p := range r.Excludes {
		if err := repo.CheckExclude(p); err != nil {
			return err
		}
	}
	if r.History == "" {
		r.History = DefaultHistory
		if r.Existing {
			r.History = KeepHistory
		}
	}
	if _, err := historyPolicy(r.History); err != nil {
		return err
	}
	r.Schedule = withScheduleDefaults(r.Schedule)
	if err := r.Schedule.validate(); err != nil {
		return err
	}
	if r.Existing {
		if (r.Passphrase == "") == (r.RecoveryKey == "") {
			return errors.New("enter either the passphrase or the recovery key")
		}
		return nil
	}
	return crypto.CheckPassphrase(r.Passphrase)
}

// Setup configures this computer. The configuration is saved last: if anything
// fails, the computer and the destinations are left as they were.
func (a *App) Setup(ctx context.Context, req SetupRequest) (result *SetupResult, err error) {
	req.Destinations = slices.Clone(req.Destinations)
	for i := range req.Destinations {
		if req.Destinations[i], err = a.resolve(req.Destinations[i]); err != nil {
			return nil, err
		}
	}
	if err := checkSetup(&req); err != nil {
		return nil, err
	}
	lock, err := a.lockJobs()
	if err != nil {
		return nil, err
	}
	defer lock.unlock()
	if err := a.reload(); err != nil {
		return nil, err
	}
	if a.Configured() && !req.Replace {
		return nil, errors.New("this computer is already set up; to change the storage, move the backup, or set it up again to start over")
	}

	found, unreachable := 0, 0
	for _, d := range req.Destinations {
		look := a.TestDestination
		if req.RestoreOnly {
			look = a.FindBackup
		}
		exists, err := look(ctx, d)
		if err != nil {
			// A redundant backup can be connected to with a member missing.
			if req.Existing && unreachable < req.Redundancy.Parity && ctx.Err() == nil {
				unreachable++
				a.logf("%v", err)
				continue
			}
			return nil, err
		}
		if exists {
			found++
			if !req.Existing {
				return nil, fmt.Errorf("destination %q: %w; connect to it instead", d.Name, repo.ErrExists)
			}
		}
	}
	if req.Existing && found < req.Redundancy.Data {
		return nil, repo.ErrNoRepository
	}

	var before []map[string]bool
	if !req.Existing {
		for _, d := range req.Destinations {
			keys, err := objectsAt(ctx, d)
			if err != nil {
				return nil, err
			}
			before = append(before, keys)
		}
	}
	s, err := a.buildStack(ctx, req.Destinations, req.Redundancy, stackOptions{strict: !req.Existing, fresh: anyDestination, read: req.RestoreOnly})
	if err != nil {
		return nil, err
	}
	defer s.backend.Close()
	for i, m := range s.members {
		if _, down := s.down[m.name]; !down && !req.RestoreOnly {
			if err := distinct(ctx, m, s.members[i+1:]); err != nil {
				return nil, err
			}
		}
	}

	// Undo steps run last first if Setup fails, even after cancellation.
	var undo []func(context.Context) error
	defer func() {
		if err == nil {
			return
		}
		ctx := context.WithoutCancel(ctx)
		for _, f := range slices.Backward(undo) {
			if e := f(ctx); e != nil {
				a.logf("cleaning up after a failed setup: %v", e)
			}
		}
	}()

	res := &SetupResult{}
	var r *repo.Repo
	if req.Existing {
		r, err = repo.Open(ctx, s.backend, repo.OpenOptions{
			Unlock: repo.Unlock{Passphrase: req.Passphrase, RecoveryKey: req.RecoveryKey}, ReadOnly: req.RestoreOnly,
		})
	} else {
		undo = append(undo, func(ctx context.Context) error {
			var errs []error
			for i, d := range req.Destinations {
				errs = append(errs, removeAdded(ctx, d, before[i]))
			}
			return errors.Join(errs...)
		})
		r, res.RecoveryKey, err = repo.Init(ctx, s.backend, repo.InitOptions{
			Passphrase: req.Passphrase, Label: "passphrase", KDF: a.kdf, Entropy: []byte(req.Entropy),
		})
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	res.RepoID = r.ID()

	host, _ := os.Hostname()
	if host == "" {
		host = "this computer"
	}
	var device string
	if req.RestoreOnly {
		if device, err = r.LocalDevice(host); err != nil {
			return nil, fmt.Errorf("making a key for this computer: %w", err)
		}
	} else {
		var info repo.KeyInfo
		if device, info, err = r.AddDevice(ctx, host); err != nil {
			return nil, fmt.Errorf("adding a key for this computer: %w", err)
		}
		if req.Existing {
			undo = append(undo, func(ctx context.Context) error { return r.RemoveKey(ctx, info.ID) })
		}
	}
	if req.Existing {
		snaps, err := r.Snapshots(ctx)
		if err != nil {
			return nil, err
		}
		res.Snapshots = len(snaps)
	}

	cfg := defaultConfig()
	cfg.Simple, cfg.RestoreOnly = req.Simple, req.RestoreOnly
	cfg.RepoID = res.RepoID
	cfg.SecretRef = res.RepoID + "." + crypto.RandomHex(4)
	cfg.Redundancy = req.Redundancy
	cfg.Sources, cfg.Excludes, cfg.Schedule = req.Sources, req.Excludes, req.Schedule
	if cfg.Retention, err = historyPolicy(req.History); err != nil {
		return nil, err
	}
	for _, d := range req.Destinations {
		cfg.Destinations = append(cfg.Destinations, d.Destination)
	}

	undo = append(undo, func(context.Context) error { return a.forgetSecrets(cfg) })
	if err := a.storeSecrets(cfg.SecretRef, req.Destinations, device); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	replaced, now := a.Config(), a.now()
	if err := a.updateState(func(s *state) {
		*s = state{OldSecrets: s.OldSecrets}
		if replaced.SecretRef != "" {
			s.keepSecrets(replaced, now)
		}
	}); err != nil {
		return nil, err
	}
	l, err := waitLock(ctx, filepath.Join(a.home, "config.lock"))
	if err != nil {
		return nil, err
	}
	defer l.unlock()
	if err := a.saveConfig(cfg); err != nil {
		return nil, err
	}
	if err := a.reload(); err != nil {
		a.logf("reading the new configuration: %v", err)
	}
	a.retire()
	a.mu.Lock()
	a.down, a.behind = map[string]string{}, map[string]bool{}
	a.mu.Unlock()
	return res, nil
}

func (a *App) storeSecrets(ref string, dests []DestinationInput, device string) error {
	for _, d := range dests {
		for _, k := range d.SecretKeys {
			v, ok := d.Secrets[k]
			if !ok {
				continue // lost already; that destination does not work
			}
			if err := a.secrets.Set(secretUser(ref, d.Name, k), v); err != nil {
				return err
			}
		}
	}
	return a.secrets.Set(secretUser(ref, deviceName, deviceSecret), device)
}

func (a *App) forgetSecrets(cfg Config) error {
	return errors.Join(a.secrets.Delete(secretUser(cfg.SecretRef, deviceName, deviceSecret)),
		a.forgetLogins(cfg.SecretRef, cfg.places()))
}

func (a *App) forgetLogins(ref string, places []Destination) error {
	var errs []error
	for _, d := range places {
		for _, k := range d.SecretKeys {
			errs = append(errs, a.secrets.Delete(secretUser(ref, d.Name, k)))
		}
	}
	return errors.Join(errs...)
}

// sameBackup checks that a destination holds the backup of this computer.
// Other credentials can lead to other storage.
func (a *App) sameBackup(ctx context.Context, cfg Config, d DestinationInput) error {
	different := errors.New("these credentials lead to a different backup")
	b, err := openToRead(ctx, d)
	if err != nil {
		return err
	}
	defer b.Close()
	b = storage.WithRetry(b, storage.RetryOptions{Attempts: 2})
	if len(cfg.Destinations) == 1 {
		device, err := a.secrets.Get(secretUser(cfg.SecretRef, deviceName, deviceSecret))
		if err != nil {
			return err
		}
		r, err := repo.Open(ctx, b, repo.OpenOptions{Unlock: repo.Unlock{DeviceSecret: device}})
		if errors.Is(err, crypto.ErrWrongSecret) {
			return errors.New("this computer's key does not open the backup there; do these credentials belong to another one?")
		}
		if err != nil {
			return err
		}
		defer r.Close()
		if r.ID() != cfg.RepoID {
			return different
		}
		return nil
	}
	// Every destination holds the same sealed repository configuration, which
	// never changes. Keys are not compared: a destination that was away when
	// one was added lacks it until it is healed.
	o, err := a.openCurrent(ctx)
	if err != nil {
		return nil // too few others to compare with; every job checks again
	}
	want, err := o.s.backend.Get(ctx, "config", 0, -1)
	if err != nil {
		return err
	}
	one, err := spread.New([]storage.Backend{b}, spread.Options{Data: 1})
	if err != nil {
		return err
	}
	got, err := one.Get(ctx, "config", 0, -1)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return different
	}
	return nil
}

// UpdateSecrets replaces the stored credentials of one destination after testing them.
// Secrets not given keep their value.
func (a *App) UpdateSecrets(ctx context.Context, destination string, secrets map[string]string) (err error) {
	lock, err := a.lockJobs()
	if err != nil {
		return err
	}
	defer lock.unlock()
	cfg, err := a.config()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(cfg.Destinations, func(d Destination) bool { return d.Name == destination })
	if i < 0 {
		return fmt.Errorf("destination %q: %w", destination, repo.ErrNotFound)
	}
	d := DestinationInput{Destination: cfg.Destinations[i], Secrets: map[string]string{}}
	for _, k := range d.SecretKeys {
		// A secret that was lost is one of those being replaced.
		if v, err := a.secrets.Get(secretUser(cfg.SecretRef, d.Name, k)); err == nil {
			d.Secrets[k] = v
		}
	}
	old := maps.Clone(d.Secrets)
	maps.Copy(d.Secrets, secrets)
	d, err = normalize(d)
	if err != nil {
		return err
	}
	look := a.TestDestination
	if cfg.RestoreOnly {
		look = a.FindBackup
	}
	exists, err := look(ctx, d)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("destination %q: %w", destination, repo.ErrNoRepository)
	}
	if err := a.sameBackup(ctx, cfg, d); err != nil {
		return fmt.Errorf("destination %q: %w", destination, err)
	}
	// Half of the old credentials with half of the new ones would lock the
	// computer out, so a failure puts the old ones back.
	defer func() {
		if err == nil {
			return
		}
		for _, k := range d.SecretKeys {
			var e error
			if v, ok := old[k]; ok {
				e = a.secrets.Set(secretUser(cfg.SecretRef, d.Name, k), v)
			} else if !slices.Contains(cfg.Destinations[i].SecretKeys, k) {
				e = a.secrets.Delete(secretUser(cfg.SecretRef, d.Name, k))
			}
			if e != nil {
				a.logf("putting back the old credentials: %v", e)
			}
		}
	}()
	for _, k := range d.SecretKeys {
		if err := a.secrets.Set(secretUser(cfg.SecretRef, d.Name, k), d.Secrets[k]); err != nil {
			return err
		}
	}
	err = a.editConfig(func(cur Config) (Config, error) {
		if i >= len(cur.Destinations) || cur.Destinations[i].Name != destination {
			return cur, errors.New("the destinations changed meanwhile")
		}
		cur.Destinations[i].SecretKeys = d.SecretKeys
		return cur, nil
	})
	a.clearDown(destination)
	a.retire()
	return err
}
