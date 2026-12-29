package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"stowaway/internal/crypto"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
	"stowaway/internal/storage/spread"
)

// distinct checks that b is not the same place as one of the others under
// another address: a copy kept twice in one place is lost all at once.
func distinct(ctx context.Context, b member, others []member) error {
	key := "locks/probe-" + crypto.RandomHex(12)
	if err := b.backend.Put(ctx, key, []byte("probe")); err != nil {
		return fmt.Errorf("destination %q: writing a test object: %w", b.name, err)
	}
	defer b.backend.Delete(context.WithoutCancel(ctx), key)
	for _, o := range others {
		if _, err := o.backend.Stat(ctx, key); err == nil {
			return fmt.Errorf("destinations %q and %q are the same place; choose another one", b.name, o.name)
		}
	}
	return ctx.Err()
}

// StartReplace rebuilds one destination of a redundant set in another place,
// for example after a provider closed the account, and switches to it. The
// other destinations stay as they are, and so does the old place.
func (a *App) StartReplace(name string, with DestinationInput) (*Job, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	index := func(cfg Config) int {
		return slices.IndexFunc(cfg.Destinations, func(d Destination) bool { return d.Name == name })
	}
	i := index(cfg)
	if i < 0 {
		return nil, fmt.Errorf("destination %q: %w", name, repo.ErrNotFound)
	}
	if cfg.Redundancy.Parity == 0 {
		return nil, errors.New("without redundancy the other destinations cannot rebuild this one; move the backup instead")
	}
	if strings.TrimSpace(with.Name) == "" {
		with.Name = name
	}
	if with, err = a.resolve(with); err != nil {
		return nil, err
	}
	dests := slices.Clone(cfg.Destinations)
	dests[i] = with.Destination
	if err := validateLayout(dests, cfg.Redundancy); err != nil {
		return nil, err
	}
	if err := validatePlaces(append(slices.Clone(dests), cfg.Copies...)); err != nil {
		return nil, err
	}
	for _, o := range cfg.places() {
		if with.Type == o.Type && maps.Equal(with.Params, o.Params) {
			return nil, fmt.Errorf("destination %q is already there; choose another place, or heal to rebuild a destination where it is", o.Name)
		}
	}
	return a.startJob(JobReplace, "user", func(ctx context.Context, run *running, cfg Config) error {
		i := index(cfg)
		if i < 0 {
			return errors.New("the destinations changed meanwhile")
		}
		return a.replace(ctx, run, cfg, i, with)
	})
}

func (a *App) replace(ctx context.Context, run *running, cfg Config, i int, with DestinationInput) error {
	name := cfg.Destinations[i].Name
	run.progress(repo.Progress{Phase: "opening"})
	old, err := a.openForJob(ctx, cfg)
	if err != nil {
		return err
	}
	exists, err := a.TestDestination(ctx, with)
	if err != nil {
		return err
	}
	dests, err := a.loadSecrets(cfg)
	if err != nil {
		a.logf("%v", err)
	}
	dests[i] = with
	st, err := a.buildStack(ctx, dests, cfg.Redundancy, stackOptions{fresh: func(n string) bool { return n == with.Name }})
	if err != nil {
		return err
	}
	defer st.backend.Close()
	if why, down := st.down[with.Name]; down {
		return fmt.Errorf("destination %q: %s", with.Name, why)
	}
	copies, closeCopies := a.reachableCopies(ctx, cfg)
	defer closeCopies()
	others := append(append(slices.Delete(slices.Clone(st.members), i, i+1), old.s.members[i]), copies...)
	if err := distinct(ctx, st.members[i], others); err != nil {
		return err
	}
	if err := clearLeftovers(ctx, old.s.backend, st.members[i], exists); err != nil {
		return err
	}

	next := cfg.clone()
	next.Destinations[i] = with.Destination
	next.SecretRef = cfg.RepoID + "." + crypto.RandomHex(4)
	done := fmt.Sprintf("%q now takes the place of %q, where nothing was deleted. ", with.Name, name)

	// A destination that still works keeps protecting the backup until the new
	// one is complete. One that is gone only holds up the backups.
	if old.s.members[i].backend.List(ctx, "keys/", func(storage.Info) error { return nil }) == nil {
		rep, err := st.spread.Heal(ctx, spread.HealOptions{Progress: func(done, total int64) {
			run.progress(repo.Progress{Phase: "healing", FilesDone: done, FilesTotal: total})
		}})
		if err != nil {
			return err
		}
		run.progress(repo.Progress{Phase: "checking"})
		left, err := st.spread.Heal(ctx, spread.HealOptions{DryRun: true})
		if err != nil {
			return err
		}
		if n := left.Repaired + int64(len(rep.Failed)); n > 0 || len(left.Unreachable) > 0 {
			err := fmt.Errorf("%s could not be rebuilt at the new place, so %q stays in use; trying again goes on from here", plural(max(n, 1), "object", "objects"), name)
			if len(rep.Failed) > 0 {
				err = fmt.Errorf("%w (first: %s)", err, rep.Failed[0])
			}
			return err
		}
		if err := a.switchTo(cfg, next, dests); err != nil {
			return err
		}
		a.healed()
		run.edit(func(j *Job) {
			j.Result = &rep
			j.Summary = done + fmt.Sprintf("Rebuilt %s (%s) there.", plural(rep.Repaired, "part", "parts"), size(rep.Bytes))
		})
		return nil
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := a.switchTo(cfg, next, dests); err != nil {
		return err
	}
	now := a.now()
	a.updateState(func(s *state) {
		delete(s.Behind, name)
		if s.Behind == nil {
			s.Behind = map[string]time.Time{}
		}
		s.Behind[with.Name], s.HealAfter = now, time.Time{}
	})
	if err := a.heal(ctx, run, next, st, false); err != nil {
		return fmt.Errorf("%s"+"Rebuilding its data stopped, and goes on by itself later: %w", done, err)
	}
	run.edit(func(j *Job) { j.Summary = done + j.Summary })
	return nil
}

// clearLeftovers makes sure that nothing at a new destination can be mistaken
// for part of a complete one: an earlier attempt or a former destination of the
// same backup may have left objects there. It refuses anything else.
func clearLeftovers(ctx context.Context, set storage.Backend, m member, hasConfig bool) error {
	foreign := fmt.Errorf("destination %q already holds another backup; choose an empty folder or bucket", m.name)
	if hasConfig {
		want, err := set.Get(ctx, "config", 0, -1)
		if err != nil {
			return err
		}
		one, err := spread.New([]storage.Backend{m.backend}, spread.Options{Data: 1})
		if err != nil {
			return err
		}
		if got, err := one.Get(ctx, "config", 0, -1); err != nil || !bytes.Equal(got, want) {
			return foreign
		}
	}
	current := map[string]bool{}
	if err := set.List(ctx, "", func(i storage.Info) error { current[i.Key] = true; return nil }); err != nil {
		return err
	}
	var extra []string
	ours := hasConfig
	err := m.backend.List(ctx, "", func(i storage.Info) error {
		switch top, _, _ := strings.Cut(i.Key, "/"); top {
		case "data", "index", "keys", "snapshots", "trash", "removed", "pins", "maps", "names":
			if current[i.Key] {
				ours = true // names are random, so this is no coincidence
			} else {
				extra = append(extra, i.Key)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(extra) > 0 && !ours {
		return foreign
	}
	if hasConfig {
		extra = append([]string{"config"}, extra...) // first: it says that the rest is complete
	}
	for _, key := range extra {
		if err := m.backend.Delete(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// switchTo makes next the configuration, if it is still cfg. dests are the
// destinations of next with their secrets.
func (a *App) switchTo(cfg, next Config, dests []DestinationInput) (err error) {
	device, err := a.secrets.Get(secretUser(cfg.SecretRef, deviceName, deviceSecret))
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			a.forgetSecrets(next)
		}
	}()
	copies, err := a.copySecrets(cfg)
	if err != nil {
		a.logf("%v", err)
	}
	if err := a.storeSecrets(next.SecretRef, append(slices.Clone(dests), copies...), device); err != nil {
		return err
	}
	err = a.editConfig(func(cur Config) (Config, error) {
		if storageKey(cur) != storageKey(cfg) {
			return cur, errors.New("the destinations changed meanwhile")
		}
		cur.Destinations, cur.Redundancy, cur.SecretRef = next.Destinations, next.Redundancy, next.SecretRef
		return cur, nil
	})
	if err != nil {
		return err
	}
	now := a.now()
	a.updateState(func(s *state) { s.keepSecrets(cfg, now) })
	a.retire()
	a.mu.Lock()
	a.down, a.behind = map[string]string{}, map[string]bool{}
	a.mu.Unlock()
	return nil
}

// oldSecrets are credentials that the configuration no longer uses. They are
// kept for a while, so that config.json.bak still works.
type oldSecrets struct {
	Since        time.Time     `json:"since"`
	Destinations []Destination `json:"destinations"`
}

const keepOldSecrets = 30 * 24 * time.Hour

func (s *state) keepSecrets(cfg Config, now time.Time) {
	if s.OldSecrets == nil {
		s.OldSecrets = map[string]oldSecrets{}
	}
	s.OldSecrets[cfg.SecretRef] = oldSecrets{now, cfg.places()}
}

// dropOldSecrets deletes credentials that went out of use long ago.
func (a *App) dropOldSecrets(cfg Config, st state, now time.Time) {
	for ref, o := range st.OldSecrets {
		if since(now, o.Since) < keepOldSecrets {
			continue
		}
		if ref != cfg.SecretRef {
			if err := a.forgetSecrets(Config{SecretRef: ref, Destinations: o.Destinations}); err != nil {
				a.logf("deleting old credentials: %v", err)
				continue
			}
		}
		a.updateState(func(s *state) { delete(s.OldSecrets, ref) })
	}
}
