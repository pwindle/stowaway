package pricing

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// Ranked is a plan priced for a profile.
type Ranked struct {
	Plan      Plan      `json:"plan"`
	Cost      Breakdown `json:"cost"`
	YearlyUSD float64   `json:"yearly_usd"`
	// FirstMonthUploadUSD is the bill for a month in which everything is
	// uploaded (charged as stored for the whole month).
	FirstMonthUploadUSD float64 `json:"first_month_upload_usd"`
	// FullRestoreUSD is the egress, retrieval and request cost of downloading
	// everything once. It is 0 if the plan's fair-use limit does not allow it.
	FullRestoreUSD float64 `json:"full_restore_usd"`
	Excluded       string  `json:"excluded,omitempty"` // why the plan is not a candidate
}

// Filter narrows the candidates. Zero values mean "no restriction", except
// that plans needing a thaw are left out unless IncludeThaw is set.
type Filter struct {
	Backends            []string `json:"backends,omitempty"`
	Providers           []string `json:"providers,omitempty"`
	Regions             []string `json:"regions,omitempty"`
	IncludeThaw         bool     `json:"include_thaw,omitempty"`
	OfficialOnly        bool     `json:"official_only,omitempty"`
	MaxMinRetentionDays int      `json:"max_min_retention_days,omitempty"` // 0 = any
	IncludeRisky        bool     `json:"include_risky,omitempty"`          // include plans with a Risk
}

func (f Filter) exclude(p Plan) string {
	has := func(list []string, v string) bool {
		return slices.ContainsFunc(list, func(s string) bool { return strings.EqualFold(s, v) })
	}
	switch {
	case p.Unsupported != "":
		return p.Unsupported
	case p.RequiresThaw && !f.IncludeThaw:
		return "needs a restore (thaw) step before data can be read"
	case p.Risk != "" && !f.IncludeRisky:
		return "not chosen by default: " + p.Risk
	case len(f.Backends) > 0 && !has(f.Backends, p.Backend):
		return "backend filtered out"
	case len(f.Providers) > 0 && !has(f.Providers, p.Provider):
		return "provider filtered out"
	case len(f.Regions) > 0 && !slices.ContainsFunc(p.Regions, func(r string) bool { return has(f.Regions, r) }):
		return "not offered in the requested region"
	case f.OfficialOnly && p.Confidence != "official":
		return "price not verified on the provider's own page"
	case f.MaxMinRetentionDays > 0 && p.MinRetentionDays > f.MaxMinRetentionDays:
		return fmt.Sprintf("minimum storage duration is %d days", p.MinRetentionDays)
	}
	return ""
}

// Rank prices every plan. Candidates come first, cheapest monthly total first
// (ties: official before secondary, then id). Excluded plans follow, ordered by
// id, with Excluded set. Callers wanting only candidates must check Excluded.
func (c *Catalog) Rank(prof Profile, f Filter) []Ranked {
	out := make([]Ranked, 0, len(c.Plans))
	for _, p := range c.Plans {
		out = append(out, price(p, prof, f))
	}
	slices.SortFunc(out, compare)
	return out
}

func price(p Plan, prof Profile, f Filter) Ranked {
	r := Ranked{Plan: p, Excluded: f.exclude(p)}
	cost, err := Estimate(p, prof)
	if err != nil {
		if r.Excluded == "" {
			r.Excluded = strings.TrimPrefix(err.Error(), "pricing: ")
		}
		return r
	}
	r.Cost = cost
	r.YearlyUSD = cost.TotalUSD * 12

	up := prof
	up.ChurnGBPerMonth, up.RestoreGBPerMonth = prof.StoredGB, 0
	noRetention := p
	noRetention.MinRetentionDays = 0 // nothing is deleted while first uploading
	if b, err := Estimate(noRetention, up); err == nil {
		r.FirstMonthUploadUSD = b.TotalUSD
	}
	pack := prof.PackMB
	if pack == 0 {
		pack = defaultPackMB
	}
	if egress, err := p.egressUSD(prof.StoredGB, prof.StoredGB); err == nil {
		r.FullRestoreUSD = egress + prof.StoredGB*p.RetrievalUSDPerGB +
			requestUSD(prof.StoredGB*1000/pack, p.FreeGets, p.GetUSDPer1000)
	}
	return r
}

func compare(a, b Ranked) int {
	if (a.Excluded == "") != (b.Excluded == "") {
		if a.Excluded == "" {
			return -1
		}
		return 1
	}
	if a.Excluded == "" {
		// Round to a micro-dollar so float noise does not decide ties.
		round := func(v float64) float64 { return math.Round(v * 1e6) }
		if n := cmp.Compare(round(a.Cost.TotalUSD), round(b.Cost.TotalUSD)); n != 0 {
			return n
		}
		// "official" sorts before "secondary".
		if n := strings.Compare(a.Plan.Confidence, b.Plan.Confidence); n != 0 {
			return n
		}
	}
	return strings.Compare(a.Plan.ID, b.Plan.ID)
}

const (
	recommendAlternatives = 4
	restoreTrapMonths     = 12
	restoreTrapPremium    = 1.25
)

// restoreTrap reports a plan where one full download costs more than a year of
// keeping the data there.
func restoreTrap(r Ranked) bool {
	return r.FullRestoreUSD > restoreTrapMonths*(r.Cost.StorageUSD+r.Cost.MinimumTopUpUSD)+1e-9
}

// Recommend returns the default pick, up to four alternatives and one sentence
// explaining the pick. The pick is the cheapest candidate, unless downloading
// everything from it costs more than twelve months of its storage bill and a
// candidate costing at most 25% more per month avoids that. With no candidate,
// the pick is the zero Ranked.
func (c *Catalog) Recommend(prof Profile, f Filter) (Ranked, []Ranked, string) {
	var eligible []Ranked
	for _, r := range c.Rank(prof, f) {
		if r.Excluded == "" {
			eligible = append(eligible, r)
		}
	}
	if len(eligible) == 0 {
		return Ranked{}, nil, "No storage plan matches these requirements."
	}
	cheapest, pick := eligible[0], 0
	if restoreTrap(cheapest) {
		for i, r := range eligible {
			if r.Cost.TotalUSD > cheapest.Cost.TotalUSD*restoreTrapPremium+1e-9 {
				break
			}
			if !restoreTrap(r) {
				pick = i
				break
			}
		}
	}
	best := eligible[pick]
	alts := slices.Delete(slices.Clone(eligible), pick, pick+1)
	alts = alts[:min(len(alts), recommendAlternatives)]

	name := func(r Ranked) string { return r.Plan.Provider + " " + r.Plan.Name }
	price := fmt.Sprintf("about $%.2f a month", best.Cost.TotalUSD)
	if best.Plan.VATExcluded {
		price += " before VAT"
	}
	restore := "downloading everything back is free"
	if best.FullRestoreUSD >= 0.005 {
		restore = fmt.Sprintf("downloading everything back once costs about $%.2f", best.FullRestoreUSD)
	}
	why := fmt.Sprintf("%s is the cheapest choice at %s, and %s.", name(best), price, restore)
	if pick != 0 {
		why = fmt.Sprintf("%s is recommended at %s, where %s, instead of the slightly cheaper %s ($%.2f a month) where that would cost $%.2f.",
			name(best), price, restore, name(cheapest), cheapest.Cost.TotalUSD, cheapest.FullRestoreUSD)
	}
	return best, alts, why
}

// Split is an erasure-coded placement across providers.
type Split struct {
	Plans        []Ranked `json:"plans"`
	DataShards   int      `json:"data_shards"`
	ParityShards int      `json:"parity_shards"`
	TotalUSD     float64  `json:"total_usd"`
}

// CheapestSplit picks the cheapest data+parity distinct providers, each holding
// StoredGB/data (churn, restore and object size are divided the same way).
// Every provider is priced as if it served its share of restores, so parity
// providers' download costs are slightly overstated.
func (c *Catalog) CheapestSplit(prof Profile, f Filter, data, parity int) (Split, error) {
	if data < 1 || parity < 0 {
		return Split{}, errors.New("pricing: need at least 1 data shard and no negative parity")
	}
	if prof.PackMB == 0 {
		prof.PackMB = defaultPackMB
	}
	n := float64(data)
	share := Profile{prof.StoredGB / n, prof.ChurnGBPerMonth / n, prof.RestoreGBPerMonth / n, prof.PackMB / n}

	s := Split{DataShards: data, ParityShards: parity}
	used := map[string]bool{}
	for _, r := range c.Rank(share, f) {
		if len(s.Plans) == data+parity || r.Excluded != "" {
			break
		}
		if used[r.Plan.Provider] {
			continue
		}
		used[r.Plan.Provider] = true
		s.Plans = append(s.Plans, r)
		s.TotalUSD += r.Cost.TotalUSD
	}
	if len(s.Plans) < data+parity {
		return Split{}, fmt.Errorf("pricing: need %d providers, only %d qualify", data+parity, len(s.Plans))
	}
	return s, nil
}

// Breakeven returns the stored GB above which p, under DefaultProfile, costs
// more per month than ref. It returns 0 if p already costs more when empty and
// +Inf if it never does within the sizes it can hold (up to 1 exabyte).
// Capacity limits of the rival itself are not considered.
func (c *Catalog) Breakeven(p Plan, ref Reference) float64 {
	over := func(gb float64) (dearer, fits bool) {
		b, err := Estimate(p, DefaultProfile(gb))
		return err == nil && b.TotalUSD > ref.MonthlyUSD+1e-9, err == nil
	}
	if d, _ := over(0); d {
		return 0
	}
	lo, hi := 0.0, 1.0
	for {
		dearer, fits := over(hi)
		if dearer {
			break
		}
		if !fits {
			// Past the largest tier: search for the step inside the range.
			hi = p.Tiers[len(p.Tiers)-1].usableGB()
			if d, _ := over(hi); !d {
				return math.Inf(1)
			}
			break
		}
		if hi >= 1e9 {
			return math.Inf(1)
		}
		lo, hi = hi, hi*2
	}
	for range 100 {
		mid := (lo + hi) / 2
		if d, _ := over(mid); d {
			hi = mid
		} else {
			lo = mid
		}
	}
	return math.Round(hi*1000) / 1000
}
