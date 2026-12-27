package pricing

import (
	"errors"
	"fmt"
	"math"
)

const (
	defaultPackMB = 64
	daysPerMonth  = 30
)

// Profile describes the backup being priced.
type Profile struct {
	StoredGB          float64 `json:"stored_gb"`
	ChurnGBPerMonth   float64 `json:"churn_gb_per_month"`   // deleted and replaced each month
	RestoreGBPerMonth float64 `json:"restore_gb_per_month"` // downloaded each month, averaged
	PackMB            float64 `json:"pack_mb"`              // average object size; 0 means 64
}

// DefaultProfile assumes 5% monthly churn and one full restore every 24 months.
func DefaultProfile(storedGB float64) Profile {
	return Profile{
		StoredGB:          storedGB,
		ChurnGBPerMonth:   storedGB * 0.05,
		RestoreGBPerMonth: storedGB / 24,
		PackMB:            defaultPackMB,
	}
}

// Breakdown is a monthly bill. TotalUSD is the sum of the *USD parts.
type Breakdown struct {
	StorageUSD      float64 `json:"storage_usd"` // includes any base subscription fee
	EgressUSD       float64 `json:"egress_usd"`
	RetrievalUSD    float64 `json:"retrieval_usd"`
	RequestUSD      float64 `json:"request_usd"`
	EarlyDeleteUSD  float64 `json:"early_delete_usd"`
	MinimumTopUpUSD float64 `json:"minimum_top_up_usd"`
	TotalUSD        float64 `json:"total_usd"`
	BilledGB        float64 `json:"billed_gb"` // capacity paid for, excluding early-deleted data
}

// Estimate returns the steady-state monthly cost of prof on p, excluding tax
// unless the plan's list price includes it.
//
// Minimum retention model: each month ChurnGBPerMonth is deleted and replaced.
// The age of deleted data is assumed to be spread evenly between zero and the
// plan's minimum M, so on average half of M is still unexpired and billed. In
// steady state that is an extra churn * (M / 30 days) / 2 GB of storage every
// month. This is deliberately on the expensive side: backup churn is mostly
// recently written data.
//
// Objects smaller than the plan's minimum object size are billed at that size.
// Uploads are one PUT and downloads one GET per PackMB. Free allowances assume
// nothing else on the account uses them. An error is returned when the data
// does not fit the largest tier, or the restore volume exceeds a hard cap.
func Estimate(p Plan, prof Profile) (Breakdown, error) {
	var b Breakdown
	for _, v := range []float64{prof.StoredGB, prof.ChurnGBPerMonth, prof.RestoreGBPerMonth, prof.PackMB} {
		if !nonNegative(v) {
			return b, errors.New("pricing: profile values must be finite and not negative")
		}
	}
	pack := prof.PackMB
	if pack == 0 {
		pack = defaultPackMB
	}
	inflate := 1.0
	if min := float64(p.MinObjectKB); pack*1000 < min {
		inflate = min / (pack * 1000)
	}

	active := prof.StoredGB * inflate
	perGB := p.StorageUSDPerTBMonth / 1000
	// Churn charges only apply to per-volume plans; flat tiers have none.
	extra := prof.ChurnGBPerMonth * inflate * float64(p.MinRetentionDays) / daysPerMonth / 2

	if len(p.Tiers) > 0 {
		t, err := p.tierFor(active)
		if err != nil {
			return b, err
		}
		b.StorageUSD = p.BaseMonthlyUSD + t.MonthlyUSD
		b.BilledGB = t.CapacityGB
	} else {
		charged := func(gb float64) float64 {
			if inc := p.BillingIncrementGB; inc > 0 {
				gb = math.Ceil(gb/inc-1e-9) * inc
			}
			return math.Max(0, gb-p.FreeStorageGB)
		}
		b.StorageUSD = p.BaseMonthlyUSD + charged(active)*perGB
		b.EarlyDeleteUSD = (charged(active+extra) - charged(active)) * perGB
		b.BilledGB = math.Max(active, p.FreeStorageGB)
		if inc := p.BillingIncrementGB; inc > 0 {
			b.BilledGB = math.Ceil(b.BilledGB/inc-1e-9) * inc
		}
	}

	egress, err := p.egressUSD(prof.StoredGB, prof.RestoreGBPerMonth)
	if err != nil {
		return Breakdown{}, err
	}
	b.EgressUSD = egress
	b.RetrievalUSD = prof.RestoreGBPerMonth * p.RetrievalUSDPerGB
	b.RequestUSD = requestUSD(prof.ChurnGBPerMonth*1000/pack, p.FreePuts, p.PutUSDPer1000) +
		requestUSD(prof.RestoreGBPerMonth*1000/pack, p.FreeGets, p.GetUSDPer1000)

	sum := b.StorageUSD + b.EgressUSD + b.RetrievalUSD + b.RequestUSD
	if !p.MinExcludesEarlyDelete {
		sum += b.EarlyDeleteUSD
	}
	b.MinimumTopUpUSD = math.Max(0, p.MinMonthlyUSD-sum)
	b.TotalUSD = sum + b.MinimumTopUpUSD
	if p.MinExcludesEarlyDelete {
		b.TotalUSD += b.EarlyDeleteUSD
	}
	return b, nil
}

// usableGB is how much of a fixed size to count on. A full one stops backups,
// and cleaning up needs room too.
func (t Tier) usableGB() float64 { return t.CapacityGB * 0.95 }

// AlmostFull finds the fixed size that storedGB fills to 85% or more. A plan
// without fixed sizes has none.
func (p Plan) AlmostFull(storedGB float64) (t Tier, ok bool) {
	for _, t := range p.Tiers {
		if storedGB <= t.CapacityGB {
			return t, storedGB >= t.CapacityGB*0.85
		}
	}
	return Tier{}, false
}

func (p Plan) tierFor(gb float64) (Tier, error) {
	for _, t := range p.Tiers {
		if gb <= t.usableGB() {
			return t, nil
		}
	}
	return Tier{}, fmt.Errorf("pricing: %s: %.0f GB does not fit the largest tier of %.0f GB with room to spare", p.ID, gb, p.Tiers[len(p.Tiers)-1].CapacityGB)
}

func (p Plan) egressUSD(storedGB, outGB float64) (float64, error) {
	if p.UnlimitedFreeEgress {
		return 0, nil
	}
	over := outGB - math.Max(p.FreeEgressGB, p.FreeEgressMultiple*storedGB)
	if over <= 1e-9 {
		return 0, nil
	}
	if p.EgressHardCap {
		return 0, fmt.Errorf("pricing: %s: restoring %.0f GB a month exceeds its fair-use egress limit", p.ID, outGB)
	}
	return over * p.EgressUSDPerGB, nil
}

func requestUSD(n float64, free int64, per1000 float64) float64 {
	return math.Max(0, math.Ceil(n-1e-9)-float64(free)) * per1000 / 1000
}
