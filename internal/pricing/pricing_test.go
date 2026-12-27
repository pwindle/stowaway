package pricing

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func catalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func plan(t *testing.T, id string) Plan {
	t.Helper()
	p, ok := catalog(t).Plan(id)
	if !ok {
		t.Fatalf("no plan %q", id)
	}
	return p
}

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.001 {
		t.Errorf("%s = %.6f, want %.6f", what, got, want)
	}
}

func total(t *testing.T, id string, prof Profile) float64 {
	t.Helper()
	b, err := Estimate(plan(t, id), prof)
	if err != nil {
		t.Fatal(err)
	}
	return b.TotalUSD
}

// 1000 GB stored, 50 GB churn, 100 GB restored, 64 MB objects:
// 781.25 -> 782 PUTs and 1562.5 -> 1563 GETs a month.
var sample = Profile{StoredGB: 1000, ChurnGBPerMonth: 50, RestoreGBPerMonth: 100, PackMB: 64}

func TestHandComputed(t *testing.T) {
	for _, c := range []struct {
		id   string
		want float64
	}{
		// (1000-10 free) GB * 6.95/1000; 100 GB egress is under 3x.
		{"b2", 6.8805},
		// Active 1000 GB * 7.99/1099.511627776 = 7.266862, topped up to 7.99.
		// Early delete on top: 50*90/30/2 = 75 GB * 0.007266862 = 0.545015.
		{"wasabi", 7.99 + 0.545015},
		// (1000-10)*0.0185 = 18.315; PUT, GET inside free quota; egress free.
		{"r2", 18.315},
		// 0.004*1000/1.073741824 = 3.725290/TB -> 3.725290 storage;
		// early 75 GB -> 0.279397; retrieval 100*0.03/1.073741824 = 2.793968;
		// egress (100 - 107.37 free) = 0; 782*0.02/1000 = 0.01564; 1563*0.01/1000 = 0.01563.
		{"aws-glacier-ir", 3.725290 + 0.279397 + 2.793968 + 0.01564 + 0.01563},
		// Base 6.49 EUR covers 1 TB and 1 TB egress: 6.49*1.0707.
		{"hetzner-object", 6.948843},
		// 1000 GB would fill BX11, so it takes BX21: 10.90*1.0707.
		{"hetzner-storagebox", 11.67063},
		// 1000*0.007 + 100*0.007 + early (50*30/30/2 = 25 GB)*0.007.
		{"storj", 7 + 0.7 + 0.175},
		// 1000 GB * 0.004 + early 75*0.004 + retrieval 100*0.03 +
		// PUT 782*0.005/1000 + GET 1563*0.0005/1000.
		{"tigris-archive-instant", 4 + 0.3 + 3 + 0.00391 + 0.000782},
	} {
		near(t, c.id, total(t, c.id, sample), c.want)
	}
}

func TestHandComputedParts(t *testing.T) {
	// DigitalOcean at 2000 GB: 250 GiB = 268.435456 GB included,
	// (2000-268.435456)*0.02/1.073741824 = 32.253...; plus 5 base.
	b, err := Estimate(plan(t, "do-spaces"), Profile{StoredGB: 2000, RestoreGBPerMonth: 1200})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "storage", b.StorageUSD, 5+(2000-268.435456)*0.018626451)
	// (1200 - 1099.511628) GB * 0.01/1.073741824.
	near(t, "egress", b.EgressUSD, 0.935868)

	// B2 egress beyond 3x: 100 GB stored, 500 GB out: (500-300)*0.01.
	b, _ = Estimate(plan(t, "b2"), Profile{StoredGB: 100, RestoreGBPerMonth: 500})
	near(t, "b2 egress", b.EgressUSD, 2)
}

func TestBoundaries(t *testing.T) {
	still := func(gb float64) Profile { return Profile{StoredGB: gb} }
	// Free tier.
	near(t, "b2 at free", total(t, "b2", still(10)), 0)
	near(t, "b2 past free", total(t, "b2", still(1010)), 6.95)
	// Tier edges.
	near(t, "box at 95%", total(t, "hetzner-storagebox", still(950)), 3.20*1.0707)
	near(t, "box past 95%", total(t, "hetzner-storagebox", still(950.001)), 10.90*1.0707)
	near(t, "box at max", total(t, "hetzner-storagebox", still(19000)), 40.60*1.0707)
	if _, err := Estimate(plan(t, "hetzner-storagebox"), still(19001)); err == nil {
		t.Error("expected an error above the largest tier")
	}
	// Minimums.
	b, _ := Estimate(plan(t, "wasabi"), still(100))
	near(t, "wasabi min", b.TotalUSD, 7.99)
	near(t, "wasabi top-up", b.MinimumTopUpUSD, 7.99-0.726686)
	near(t, "wasabi 1 TiB", total(t, "wasabi", still(1099.511627776)), 7.99)
	near(t, "storj min", total(t, "storj", still(100)), 5)
	near(t, "idrive min", total(t, "idrive-e2", still(0)), 6)
	// Billing increments.
	near(t, "contabo 250", total(t, "contabo", still(250)), 2.49*1.0707)
	near(t, "contabo 251", total(t, "contabo", still(251)), 4.98*1.0707)
	// Base fee plus included storage.
	near(t, "vultr included", total(t, "vultr", still(1000)), 18)
	near(t, "vultr over", total(t, "vultr", still(1100)), 19.8)
	// Fair-use cap.
	if _, err := Estimate(plan(t, "wasabi"), Profile{StoredGB: 100, RestoreGBPerMonth: 101}); err == nil {
		t.Error("expected wasabi to refuse egress above stored volume")
	}
	// Small objects are billed at the minimum size: 32 KB against 64 KB doubles.
	b, _ = Estimate(plan(t, "hetzner-object"), Profile{StoredGB: 2000, PackMB: 0.032})
	near(t, "min object billed GB", b.BilledGB, 4000)
	if _, err := Estimate(plan(t, "b2"), still(math.NaN())); err == nil {
		t.Error("expected NaN to be rejected")
	}
}

func TestHomeSizes(t *testing.T) {
	// Monthly USD of fixed-size and slice plans.
	sizes := []float64{380, 700, 940, 1000, 1500, 2000}
	for id, want := range map[string][]float64{
		"hetzner-storagebox":     {3.42624, 3.42624, 3.42624, 11.67063, 11.67063, 11.67063},
		"infomaniak-swissbackup": {4.015125, 4.015125, 4.015125, 7.998129, 7.998129, 20.000676},
		"filen":                  {3.568, 8.029, 8.029, 8.029, 8.029, 8.029},
		"interserver-storage":    {3, 3, 3, 3, 6, 6},
		"mega-s4":                {16.0605, 16.0605, 16.0605, 16.0605, 16.0605, 16.0605},
		"filone":                 {5.99, 5.99, 5.99, 5.99, 8.985, 11.98},
		"hippius":                {2.28, 4.2, 5.64, 6, 9, 12},
	} {
		for i, gb := range sizes {
			near(t, fmt.Sprintf("%s at %v", id, gb), total(t, id, Profile{StoredGB: gb}), want[i])
		}
	}
}

func TestNotPickedByDefault(t *testing.T) {
	c := catalog(t)
	ids := []string{"storj", "filone", "hippius", "interserver-storage"}
	for _, r := range c.Rank(DefaultProfile(1000), Filter{}) {
		if slices.Contains(ids, r.Plan.ID) && (r.Excluded == "" || r.Cost.TotalUSD == 0) {
			t.Errorf("%s: must be priced but not a candidate", r.Plan.ID)
		}
	}
}

func TestBreakdownSums(t *testing.T) {
	for _, p := range catalog(t).Plans {
		b, err := Estimate(p, sample)
		if err != nil {
			t.Fatalf("%s: %v", p.ID, err)
		}
		near(t, p.ID, b.TotalUSD, b.StorageUSD+b.EgressUSD+b.RetrievalUSD+b.RequestUSD+b.EarlyDeleteUSD+b.MinimumTopUpUSD)
	}
}

func TestMonotonic(t *testing.T) {
	for _, p := range catalog(t).Plans {
		prev := -1.0
		for gb := 0.0; gb <= 200000; gb += 1 + gb*0.03 {
			b, err := Estimate(p, DefaultProfile(gb))
			if err != nil {
				break
			}
			if b.TotalUSD < prev-1e-9 {
				t.Errorf("%s: cost fell at %.0f GB", p.ID, gb)
				break
			}
			prev = b.TotalUSD
		}
	}
}

func TestRank(t *testing.T) {
	c := catalog(t)
	for _, gb := range []float64{0, 100, 1000, 5000, 20000} {
		got := c.Rank(DefaultProfile(gb), Filter{})
		if !reflect.DeepEqual(got, c.Rank(DefaultProfile(gb), Filter{})) {
			t.Fatal("rank is not deterministic")
		}
		reversed := *c
		reversed.Plans = append([]Plan(nil), c.Plans...)
		for i, j := 0, len(reversed.Plans)-1; i < j; i, j = i+1, j-1 {
			reversed.Plans[i], reversed.Plans[j] = reversed.Plans[j], reversed.Plans[i]
		}
		if !reflect.DeepEqual(got, reversed.Rank(DefaultProfile(gb), Filter{})) {
			t.Fatal("rank depends on catalog order")
		}
		if len(got) != len(c.Plans) || got[0].Excluded != "" {
			t.Fatal("expected every plan, candidates first")
		}
		excluded, prev := false, 0.0
		for _, r := range got {
			if r.Excluded != "" {
				excluded = true
				continue
			}
			if excluded || r.Cost.TotalUSD < prev-1e-6 {
				t.Fatalf("out of order at %s", r.Plan.ID)
			}
			if r.Plan.RequiresThaw || r.Plan.Unsupported != "" {
				t.Fatalf("%s must not be a candidate", r.Plan.ID)
			}
			prev = r.Cost.TotalUSD
		}
	}
	f := Filter{Backends: []string{"s3"}, OfficialOnly: true, MaxMinRetentionDays: 30, Regions: []string{"eu-central-003", "fsn1"}}
	for _, r := range c.Rank(sample, f) {
		if r.Excluded == "" && r.Plan.ID != "b2" && r.Plan.ID != "hetzner-object" {
			t.Errorf("filter let %s through", r.Plan.ID)
		}
	}
}

func TestTiePrefersOfficial(t *testing.T) {
	p := plan(t, "b2")
	a, b := p, p
	a.ID, a.Confidence = "a", "secondary"
	b.ID, b.Confidence = "b", "official"
	c := &Catalog{Plans: []Plan{a, b}}
	if got := c.Rank(sample, Filter{})[0].Plan.ID; got != "b" {
		t.Errorf("got %s first", got)
	}
}

func TestFirstMonthAndRestore(t *testing.T) {
	c := &Catalog{Plans: []Plan{plan(t, "r2-ia")}}
	r := c.Rank(Profile{StoredGB: 1000, PackMB: 64}, Filter{})[0]
	// 10.00 storage + 15625 PUTs * 0.009/1000.
	near(t, "first month", r.FirstMonthUploadUSD, 10.140625)
	// 1000 * 0.01 retrieval + 15625 GETs * 0.0009/1000.
	near(t, "full restore", r.FullRestoreUSD, 10.014063)
}

func TestSplit(t *testing.T) {
	c := catalog(t)
	s, err := c.CheapestSplit(DefaultProfile(3000), Filter{}, 3, 2)
	if err != nil {
		t.Fatal(err)
	}
	seen, sum := map[string]bool{}, 0.0
	for _, r := range s.Plans {
		if seen[r.Plan.Provider] || r.Excluded != "" {
			t.Errorf("bad member %s", r.Plan.ID)
		}
		seen[r.Plan.Provider] = true
		near(t, r.Plan.ID, r.Cost.TotalUSD, total(t, r.Plan.ID, Profile{1000, 50, 125.0 / 3, 64.0 / 3}))
		sum += r.Cost.TotalUSD
	}
	if len(s.Plans) != 5 {
		t.Fatalf("got %d members", len(s.Plans))
	}
	near(t, "total", s.TotalUSD, sum)
	if _, err := c.CheapestSplit(sample, Filter{Providers: []string{"Hetzner"}}, 1, 1); err == nil {
		t.Error("one provider cannot make two shards")
	}
	if _, err := c.CheapestSplit(sample, Filter{}, 0, 1); err == nil {
		t.Error("zero data shards must fail")
	}
}

func TestBreakeven(t *testing.T) {
	c := catalog(t)
	ref := c.References[0]
	for _, p := range c.Plans {
		gb := c.Breakeven(p, ref)
		if math.IsInf(gb, 1) || gb == 0 {
			continue
		}
		if total(t, p.ID, DefaultProfile(gb+0.01)) <= ref.MonthlyUSD {
			t.Errorf("%s: not dearer just above %v", p.ID, gb)
		}
		if total(t, p.ID, DefaultProfile(gb-0.01)) > ref.MonthlyUSD+1e-9 {
			t.Errorf("%s: already dearer below %v", p.ID, gb)
		}
	}
	near(t, "box", c.Breakeven(plan(t, "hetzner-storagebox"), ref), 950)
	if gb := c.Breakeven(plan(t, "vultr"), ref); gb != 0 {
		t.Errorf("vultr breakeven = %v", gb)
	}
	if gb := c.Breakeven(plan(t, "b2"), Reference{Name: "x", MonthlyUSD: 1e12}); !math.IsInf(gb, 1) {
		t.Errorf("want +Inf, got %v", gb)
	}
}

func TestCatalogValid(t *testing.T) {
	c := catalog(t)
	if c.Updated == "" || c.FX["EUR"] == 0 || len(c.References) == 0 {
		t.Error("catalog metadata missing")
	}
	for _, p := range c.Plans {
		if p.Currency == "" || c.FX[p.Currency] == 0 {
			t.Errorf("%s: incomplete", p.ID)
		}
		if p.EndpointVerified != (p.EndpointTemplate != "") {
			t.Errorf("%s: endpoint_verified does not match the template", p.ID)
		}
		// rclone plans have no address: the user sets up an rclone remote.
		if !p.EndpointVerified && p.Unsupported == "" && p.Backend != "rclone" && !strings.Contains(p.Notes, "paste the one shown") {
			t.Errorf("%s: must tell the user to paste the endpoint", p.ID)
		}
		if p.DefaultRegion != "" && !slices.Contains(p.Regions, p.DefaultRegion) {
			t.Errorf("%s: default region not listed", p.ID)
		}
		if p.Backend == "sftp" && p.Port != 22 {
			t.Errorf("%s: port %d", p.ID, p.Port)
		}
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	load := func(s string) error {
		path := filepath.Join(dir, "c.json")
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadFile(path)
		return err
	}
	if err := load(string(embedded)); err != nil {
		t.Fatal(err)
	}
	const head = `{"version":1,"plans":[{"id":"a","provider":"A","name":"A","backend":"s3","class":"hot","source_url":"https://x","verified_at":"2026-12-22","confidence":"official",`
	if err := load(head + `"storage_usd_per_tb_month":1}]}`); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{
		"negative":            head + `"storage_usd_per_tb_month":-1}]}`,
		"typo":                head + `"storage_usd_per_tb_month":1,"egres_usd_per_gb":1}]}`,
		"no price":            head + `"notes":""}]}`,
		"trailing":            head + `"storage_usd_per_tb_month":1}]} x`,
		"empty":               `{}`,
		"unverified endpoint": head + `"storage_usd_per_tb_month":1,"endpoint_template":"evil.example"}]}`,
		"params mismatch":     head + `"storage_usd_per_tb_month":1,"endpoint_params":["region"]}]}`,
	} {
		if load(s) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := LoadFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
}

func TestRisky(t *testing.T) {
	c := catalog(t)
	for _, r := range c.Rank(sample, Filter{}) {
		if r.Plan.Risk != "" && r.Excluded == "" {
			t.Errorf("%s is risky but a candidate", r.Plan.ID)
		}
	}
	only := Filter{Providers: []string{"Storj"}}
	if best, _, _ := c.Recommend(sample, only); best.Plan.ID != "" {
		t.Errorf("recommended %s", best.Plan.ID)
	}
	only.IncludeRisky = true
	if best, _, _ := c.Recommend(sample, only); best.Plan.ID != "storj" {
		t.Errorf("got %q", best.Plan.ID)
	}
	s, err := c.CheapestSplit(sample, Filter{}, 3, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range s.Plans {
		if r.Plan.Risk != "" {
			t.Errorf("split uses risky %s", r.Plan.ID)
		}
	}
}

func TestRecommendRestoreTrap(t *testing.T) {
	// 1000 GB, no churn or routine restores. "trap" stores for $4 but a full
	// download costs $100 > 12 * $4.
	mk := func(id string, rate, retrieval float64) Plan {
		return Plan{ID: id, Provider: id, Name: "plan", Backend: "s3", Class: "hot", Confidence: "official",
			StorageUSDPerTBMonth: rate, RetrievalUSDPerGB: retrieval, UnlimitedFreeEgress: true}
	}
	prof := Profile{StoredGB: 1000}
	for _, tc := range []struct {
		otherRate float64
		want      string
	}{
		{5, "open"},    // exactly 25% more: take it
		{5.01, "trap"}, // too expensive: keep the cheapest
	} {
		c := &Catalog{Plans: []Plan{mk("open", tc.otherRate, 0), mk("trap", 4, 0.1)}}
		best, alts, why := c.Recommend(prof, Filter{})
		if best.Plan.ID != tc.want || len(alts) != 1 || alts[0].Plan.ID == tc.want {
			t.Errorf("rate %v: best %s, alternatives %d", tc.otherRate, best.Plan.ID, len(alts))
		}
		if !strings.Contains(why, "$100.00") || !strings.Contains(why, "a month") {
			t.Errorf("sentence: %s", why)
		}
		if tc.want == "open" && !strings.Contains(why, "free") {
			t.Errorf("sentence: %s", why)
		}
	}
}

func TestRecommendReal(t *testing.T) {
	c := catalog(t)
	best, alts, why := c.Recommend(DefaultProfile(900), Filter{})
	if best.Plan.ID != "hetzner-storagebox" || len(alts) != 4 {
		t.Errorf("got %s with %d alternatives", best.Plan.ID, len(alts))
	}
	want := "Hetzner Storage Box (BX11-BX41) is the cheapest choice at about $3.43 a month before VAT, and downloading everything back is free."
	if why != want {
		t.Errorf("sentence: %s", why)
	}
}
