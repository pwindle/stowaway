package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"stowaway/internal/pricing"
	"stowaway/internal/repo"
)

const pricesFile = "prices.json"

// catalog is the user's price list if there is one, else the built-in one.
func (a *App) catalog() (*pricing.Catalog, error) {
	path := filepath.Join(a.home, pricesFile)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return pricing.LoadFile(path)
	}
	return pricing.Load()
}

func layoutOrSingle(data, parity int) (int, int, error) {
	if data == 0 {
		data = 1
	}
	if data < 1 || parity < 0 || data+parity > 32 {
		return 0, 0, errors.New("the layout needs at least one data destination and at most 32 in all")
	}
	return data, parity, nil
}

// choice is the storage recommended for a backup.
type choice struct {
	best    []pricing.Ranked
	total   float64
	why     string
	ranking []pricing.Ranked // all plans, for one destination's share
}

// cheapest picks the plans for a backup of storedGB.
func cheapest(cat *pricing.Catalog, storedGB float64, data, parity int, f pricing.Filter) (choice, error) {
	prof := pricing.DefaultProfile(storedGB)
	var c choice
	n := float64(data)
	c.ranking = cat.Rank(pricing.Profile{
		StoredGB: prof.StoredGB / n, ChurnGBPerMonth: prof.ChurnGBPerMonth / n,
		RestoreGBPerMonth: prof.RestoreGBPerMonth / n, PackMB: prof.PackMB / n,
	}, f)
	if data == 1 && parity == 0 {
		pick, _, why := cat.Recommend(prof, f)
		if pick.Plan.ID == "" {
			return c, errors.New(why)
		}
		c.best, c.total, c.why = []pricing.Ranked{pick}, pick.Cost.TotalUSD, why
		return c, nil
	}
	split, err := cat.CheapestSplit(prof, f, data, parity)
	if err != nil {
		return c, err
	}
	names := make([]string, len(split.Plans))
	for i, r := range split.Plans {
		names[i] = r.Plan.Provider
	}
	c.best, c.total = split.Plans, split.TotalUSD
	c.why = fmt.Sprintf("Spreading over %s is the cheapest %d+%d layout at about $%.2f a month; any %d of the %d can be lost.",
		strings.Join(names, ", "), data, parity, split.TotalUSD, parity, data+parity)
	return c, nil
}

// Recommend finds the cheapest suitable storage for a backup of the given size.
func (a *App) Recommend(r RecommendRequest) (*Recommendation, error) {
	data, parity, err := layoutOrSingle(r.Data, r.Parity)
	if err != nil {
		return nil, err
	}
	if !(r.SizeGB >= 0) || math.IsInf(r.SizeGB, 1) {
		return nil, errors.New("the size must be a number of gigabytes")
	}
	cat, err := a.catalog()
	if err != nil {
		return nil, err
	}
	c, err := cheapest(cat, r.SizeGB, data, parity, r.Filter)
	if err != nil {
		return nil, err
	}
	return &Recommendation{
		SizeGB: r.SizeGB, Best: c.best, MonthlyUSD: c.total, Why: c.why,
		Ranking: c.ranking, References: cat.References, CatalogDate: cat.Updated,
	}, nil
}

// priced is one destination's plan with the cost of its share.
func priced(cat *pricing.Catalog, planID string, shareGB float64) (pricing.Ranked, bool) {
	p, ok := cat.Plan(planID)
	if !ok {
		return pricing.Ranked{}, false
	}
	one := pricing.Catalog{Plans: []pricing.Plan{p}}
	r := one.Rank(pricing.DefaultProfile(shareGB), pricing.Filter{IncludeThaw: true})[0]
	return r, r.Cost.TotalUSD > 0 || r.Excluded == ""
}

func storedGB(st *repo.Stats) float64 { return float64(st.StoredBytes+st.TrashBytes) / 1e9 }

// almostFull warns of storage bought in a fixed size that may soon be full.
// Which size the user has is not known, so it is the smallest that fits.
func (a *App) almostFull(cfg Config, st *repo.Stats) []string {
	cat, err := a.catalog()
	if err != nil || st == nil {
		return nil
	}
	var out []string
	check := func(d Destination, gb float64) {
		p, _ := cat.Plan(d.PlanID)
		if t, ok := p.AlmostFull(gb); ok {
			out = append(out, fmt.Sprintf("%q holds %s. If you have the size with %s, choose a larger one or keep less history before it is full: then backups stop.",
				d.Name, size(int64(gb*1e9)), size(int64(t.CapacityGB*1e9))))
		}
	}
	for _, d := range cfg.Destinations {
		check(d, storedGB(st)/float64(max(cfg.Redundancy.Data, 1)))
	}
	for _, d := range cfg.Copies {
		check(d, storedGB(st))
	}
	return out
}

// currentCost is the monthly bill, if every destination has a known plan.
func (a *App) currentCost(cfg Config, st *repo.Stats) (float64, bool) {
	cat, err := a.catalog()
	if err != nil {
		return 0, false
	}
	total := 0.0
	share := storedGB(st) / float64(max(cfg.Redundancy.Data, 1))
	for _, d := range cfg.Destinations {
		r, ok := priced(cat, d.PlanID, share)
		if !ok {
			return 0, false
		}
		total += r.Cost.TotalUSD
	}
	for _, d := range cfg.Copies {
		if r, ok := priced(cat, d.PlanID, storedGB(st)); ok {
			total += r.Cost.TotalUSD
		} else if d.Type != "local" {
			return 0, false
		}
	}
	return total, true
}

// Cost compares what the user pays with the cheapest alternative.
func (a *App) Cost(ctx context.Context) (*CostReport, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	st := a.loadState().Stats
	o, err := a.openCurrent(ctx)
	if err == nil {
		var fresh *repo.Stats
		if fresh, err = o.r.Stats(ctx); err == nil {
			st = fresh
			now := a.now()
			a.updateState(func(s *state) { s.Stats, s.StatsTime = fresh, now })
		}
	}
	if st == nil {
		return nil, err
	}
	return a.costReport(cfg, st)
}

func (a *App) costReport(cfg Config, st *repo.Stats) (*CostReport, error) {
	cat, err := a.catalog()
	if err != nil {
		return nil, err
	}
	data, parity := max(cfg.Redundancy.Data, 1), cfg.Redundancy.Parity
	rep := &CostReport{StoredGB: storedGB(st), References: cat.References, Current: []pricing.Ranked{},
		Copies: []pricing.Ranked{}, PaybackMonths: -1}
	share := rep.StoredGB / float64(data)
	download := []float64{}
	for _, d := range cfg.Destinations {
		r, ok := priced(cat, d.PlanID, share)
		if !ok {
			rep.UnknownPricing = append(rep.UnknownPricing, d.Name)
			continue
		}
		rep.Current = append(rep.Current, r)
		rep.CurrentUSD += r.Cost.TotalUSD
		download = append(download, r.FullRestoreUSD)
	}
	for _, d := range cfg.Copies {
		if r, ok := priced(cat, d.PlanID, rep.StoredGB); ok {
			rep.Copies = append(rep.Copies, r)
			rep.CopiesUSD += r.Cost.TotalUSD
		}
	}
	rep.OverBudget = cfg.MonthlyBudgetUSD > 0 && len(rep.UnknownPricing) == 0 && rep.CurrentUSD+rep.CopiesUSD > cfg.MonthlyBudgetUSD
	c, err := cheapest(cat, rep.StoredGB, data, parity, pricing.Filter{})
	if err != nil {
		return nil, err
	}
	rep.Best, rep.BestUSD = c.best, c.total
	if len(rep.UnknownPricing) > 0 {
		return rep, nil
	}
	// Moving means downloading the data once (from the cheapest members that
	// together hold it) and uploading it to the new ones.
	slices.Sort(download)
	for _, v := range download[:min(data, len(download))] {
		rep.MoveCostUSD += v
	}
	for _, b := range c.best {
		puts := math.Ceil(share * 1000 / 64)
		rep.MoveCostUSD += math.Max(0, puts-float64(b.Plan.FreePuts)) * b.Plan.PutUSDPer1000 / 1000
	}
	if saving := rep.CurrentUSD - rep.BestUSD; saving >= 1 && saving > 0.1*rep.CurrentUSD {
		rep.SavingUSD = saving
		rep.PaybackMonths = rep.MoveCostUSD / saving
	}
	return rep, nil
}
