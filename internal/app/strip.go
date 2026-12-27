package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"stowaway/internal/pricing"
	"stowaway/internal/repo"
)

// Usage is repo.Usage with what it costs.
type Usage struct {
	*repo.Usage
	// MonthlyUSD is about what the selection costs with the storage in use, or
	// with the cheapest if there is none. History comes on top.
	MonthlyUSD float64 `json:"monthly_usd"`
	// SavingUSD is what leaving something out saves a month: by the ID of a group,
	// or by the pattern of a suggestion.
	SavingUSD map[string]float64 `json:"saving_usd"`
	// Fast is set if the file tables of the drives were read. FastError is why not,
	// if that was asked for.
	Fast      bool   `json:"fast"`
	FastError string `json:"fast_error,omitempty"`
}

// monthly returns a function for the price of a number of bytes.
func (a *App) monthly() func(bytes int64) float64 {
	none := func(int64) float64 { return 0 }
	cat, err := a.catalog()
	if err != nil {
		return none
	}
	cfg := a.Config()
	if a.Configured() {
		if _, ok := a.currentCost(cfg, &repo.Stats{StoredBytes: 1e9}); ok {
			return func(bytes int64) float64 {
				usd, _ := a.currentCost(cfg, &repo.Stats{StoredBytes: max(bytes, 0)})
				return usd
			}
		}
	}
	return func(bytes int64) float64 {
		c, err := cheapest(cat, float64(max(bytes, 0))/1e9, 1, 0, pricing.Filter{})
		if err != nil {
			return 0
		}
		return c.total
	}
}

func (a *App) priceUsage(u *repo.Usage) *Usage {
	price := a.monthly()
	out := &Usage{Usage: u, MonthlyUSD: price(u.Bytes), SavingUSD: map[string]float64{}}
	for _, g := range u.Groups {
		if g.LeftOut {
			out.SavingUSD[g.ID] = max(0, price(u.Bytes+g.Bytes)-out.MonthlyUSD)
		} else if g.Bytes > 0 {
			out.SavingUSD[g.ID] = max(0, out.MonthlyUSD-price(u.Bytes-g.Bytes))
		}
	}
	for _, s := range u.Suggestions {
		out.SavingUSD[s.Pattern] = max(0, out.MonthlyUSD-price(u.Bytes-s.Bytes))
	}
	return out
}

// HistoryUsage says which files of this computer fill the history.
func (a *App) HistoryUsage(ctx context.Context) (*repo.HistoryUsage, error) {
	r, err := a.Repo(ctx)
	if err != nil {
		return nil, err
	}
	u, err := r.HistoryUsage(ctx, "")
	if err != nil {
		return nil, err
	}
	u.Items = u.Items[:min(len(u.Items), 100)]
	return u, nil
}

// StripPreview says what StartStrip would do.
type StripPreview struct {
	repo.StripResult
	SavingUSD float64 `json:"saving_usd"` // a month
	// UndoDays is for how long it can be undone. Only then the space is free.
	UndoDays int `json:"undo_days"`
}

// PreviewStrip finds out what taking everything that matches the patterns out of
// the old backups would free.
func (a *App) PreviewStrip(ctx context.Context, excludes []string) (*StripPreview, error) {
	if err := mayStrip(a.Config(), a.loadState()); err != nil {
		return nil, err
	}
	r, err := a.Repo(ctx)
	if err != nil {
		return nil, err
	}
	res, err := r.Strip(ctx, repo.StripOptions{Excludes: excludes, DryRun: true})
	if err != nil {
		return nil, err
	}
	p := &StripPreview{StripResult: *res, UndoDays: a.Config().TrashDays}
	if st := a.loadState().Stats; st != nil {
		price, now := a.monthly(), st.StoredBytes+st.TrashBytes
		p.SavingUSD = max(0, price(now)-price(now-res.Bytes))
	}
	return p, nil
}

func mayStrip(cfg Config, st state) error {
	if cfg.AppendOnly {
		return errors.New("this computer only adds backups (append only) and never changes old ones")
	}
	return st.mayDelete()
}

// StartStrip takes everything that matches the patterns out of the old backups
// of this computer. RestoreRemoved undoes that until the space is freed.
func (a *App) StartStrip(excludes []string) (*Job, error) {
	if len(excludes) == 0 {
		return nil, errors.New("nothing was chosen to be removed from the old backups")
	}
	for _, p := range excludes {
		if err := repo.CheckExclude(p); err != nil {
			return nil, err
		}
	}
	if err := mayStrip(a.Config(), a.loadState()); err != nil {
		return nil, err
	}
	return a.startJob(JobStrip, "user", func(ctx context.Context, r *running, cfg Config) error {
		if err := mayStrip(cfg, a.loadState()); err != nil {
			return err // since a moment ago
		}
		r.progress(repo.Progress{Phase: "opening"})
		o, err := a.openForJob(ctx, cfg)
		if err != nil {
			return err
		}
		res, err := o.r.Strip(ctx, repo.StripOptions{Excludes: excludes, Progress: r.progress})
		if err != nil {
			return err
		}
		a.saveStats(ctx, o.r)
		r.edit(func(j *Job) {
			j.Result = res
			if res.Snapshots == 0 {
				j.Summary = "The old backups hold nothing of it."
				return
			}
			j.Summary = fmt.Sprintf("Took up to %s out of %s. This frees %s after %s; until then it can be undone.",
				files(res.Files), plural(int64(res.Snapshots), "old backup", "old backups"), size(res.Bytes), plural(int64(cfg.TrashDays), "day", "days"))
			if res.Skipped > 0 {
				j.Summary += fmt.Sprintf(" %s could not be changed because of damage.", plural(int64(res.Skipped), "backup", "backups"))
			}
		})
		return nil
	})
}

// OwnPatterns returns the patterns that the user chose, without comments.
func OwnPatterns(excludes []string) []string {
	var out []string
	for _, p := range excludes {
		if p = strings.TrimSpace(p); p != "" && !strings.HasPrefix(p, "#") {
			out = append(out, p)
		}
	}
	return out
}
