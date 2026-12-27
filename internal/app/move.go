package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"stowaway/internal/crypto"
	"stowaway/internal/migrate"
	"stowaway/internal/repo"
)

// StartMove copies the repository to new storage, verifies it, and switches the
// configuration. The old copy is left alone.
func (a *App) StartMove(to []DestinationInput, r Redundancy) (*Job, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	if r == (Redundancy{}) && len(to) == 1 {
		r = Redundancy{Data: 1}
	}
	to = slices.Clone(to)
	plain := make([]Destination, len(to))
	for i := range to {
		if to[i], err = a.resolve(to[i]); err != nil {
			return nil, err
		}
		plain[i] = to[i].Destination
	}
	if err := validateLayout(plain, r); err != nil {
		return nil, err
	}
	// Writing a new layout over a destination in use would destroy the old copy.
	for _, n := range plain {
		for _, o := range cfg.places() {
			if n.Type == o.Type && maps.Equal(n.Params, o.Params) {
				return nil, fmt.Errorf("destination %q is where the backup is now; choose somewhere else", n.Name)
			}
		}
	}
	if err := validatePlaces(append(slices.Clone(plain), cfg.Copies...)); err != nil {
		return nil, err
	}
	return a.startJob(JobMove, "user", func(ctx context.Context, run *running, cfg Config) error {
		return a.move(ctx, run, cfg, to, r)
	})
}

func (a *App) move(ctx context.Context, run *running, cfg Config, to []DestinationInput, r Redundancy) error {
	run.progress(repo.Progress{Phase: "opening"})
	old, err := a.openForJob(ctx, cfg)
	if err != nil {
		return err
	}
	for _, d := range to {
		if _, err := a.TestDestination(ctx, d); err != nil {
			return err
		}
	}
	dst, err := a.buildStack(ctx, to, r, stackOptions{strict: true, fresh: anyDestination})
	if err != nil {
		return err
	}
	defer dst.backend.Close()
	copies, done := a.reachableCopies(ctx, cfg)
	defer done()
	inUse := append(slices.Clone(old.s.members), copies...)
	for i, m := range dst.members {
		if err := distinct(ctx, m, append(slices.Clone(dst.members[i+1:]), inUse...)); err != nil {
			return err
		}
	}

	copied, err := migrate.Copy(ctx, old.s.backend, dst.backend, migrate.Options{Progress: func(p migrate.Progress) {
		run.progress(repo.Progress{Phase: "copying", FilesDone: p.ObjectsDone, FilesTotal: p.ObjectsTotal,
			BytesDone: p.BytesDone, BytesTotal: p.BytesTotal, BytesUploaded: p.BytesDone})
	}})
	if err != nil {
		return err
	}

	run.progress(repo.Progress{Phase: "checking"})
	device, err := a.secrets.Get(secretUser(cfg.SecretRef, deviceName, deviceSecret))
	if err != nil {
		return err
	}
	moved, err := repo.Open(ctx, dst.backend, repo.OpenOptions{Unlock: repo.Unlock{DeviceSecret: device}})
	if err != nil {
		return fmt.Errorf("opening the copy: %w", err)
	}
	defer moved.Close()
	if moved.ID() != cfg.RepoID {
		return errors.New("the copy is not the same backup")
	}
	// What was there before may be the remains of something, so it is read. The
	// rest was only just written.
	o := repo.CheckOptions{Progress: run.progress, ReadData: copied.Copied < copied.Objects, SampleBytes: max(int64(cfg.VerifyMB), 64) << 20}
	if !slices.ContainsFunc(to, func(d DestinationInput) bool { return d.Type != "local" }) {
		o.SampleBytes = 0 // costs nothing
	}
	check, err := moved.Check(ctx, o)
	if err != nil {
		return fmt.Errorf("checking the copy: %w", err)
	}
	if !check.OK() {
		return fmt.Errorf("the copy has problems and will not be used, first: %s", check.Problems[0])
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	next := cfg.clone()
	next.SecretRef = cfg.RepoID + "." + crypto.RandomHex(4)
	next.Redundancy, next.Destinations = r, nil
	for _, d := range to {
		next.Destinations = append(next.Destinations, d.Destination)
	}
	if err := a.switchTo(cfg, next, to); err != nil {
		return err
	}
	a.healed()
	run.edit(func(j *Job) {
		j.Result = &copied
		j.Summary = fmt.Sprintf("Moved the backup: copied %s (%s) and checked it. The old copy was not deleted.",
			plural(int64(copied.Copied), "object", "objects"), size(copied.Bytes))
	})
	return nil
}
