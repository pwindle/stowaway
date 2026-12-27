// Package pricing holds a dated catalog of storage list prices and estimates
// what a given backup would cost on each of them.
package pricing

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed catalog.json
var embedded []byte

var placeholder = regexp.MustCompile(`\{(\w+)\}`)

// Tier is one flat capacity step.
type Tier struct {
	CapacityGB float64 `json:"capacity_gb"`
	MonthlyUSD float64 `json:"monthly_usd"`
}

// Plan is one provider offer. All money is USD (converted with Catalog.FX) and
// all volumes are decimal (1 GB = 1e9 bytes); prices published per GiB or TiB
// are normalised when the catalog is built.
type Plan struct {
	ID           string `json:"id"`
	Provider     string `json:"provider"`
	Name         string `json:"name"`
	Backend      string `json:"backend"` // "s3", "sftp", "webdav" or "rclone"
	Class        string `json:"class"`   // "hot", "cool" or "archive"
	RequiresThaw bool   `json:"requires_thaw,omitempty"`
	// StorageClass must be requested on upload to get this price.
	StorageClass string `json:"storage_class,omitempty"`

	StorageUSDPerTBMonth float64 `json:"storage_usd_per_tb_month"`
	Tiers                []Tier  `json:"tiers,omitempty"` // ascending; if set, the smallest that fits is billed
	// BaseMonthlyUSD is a subscription fee charged in addition to usage; it
	// buys FreeStorageGB (and usually FreeEgressGB).
	BaseMonthlyUSD     float64 `json:"base_monthly_usd,omitempty"`
	BillingIncrementGB float64 `json:"billing_increment_gb,omitempty"` // storage is rounded up to this step
	// MinMonthlyUSD is a floor on the bill.
	MinMonthlyUSD float64 `json:"min_monthly_usd,omitempty"`
	// MinExcludesEarlyDelete: the floor covers active data only and early
	// deletion charges are added on top of it.
	MinExcludesEarlyDelete bool    `json:"min_excludes_early_delete,omitempty"`
	FreeStorageGB          float64 `json:"free_storage_gb,omitempty"`

	EgressUSDPerGB      float64 `json:"egress_usd_per_gb,omitempty"`
	FreeEgressGB        float64 `json:"free_egress_gb,omitempty"`
	FreeEgressMultiple  float64 `json:"free_egress_multiple,omitempty"` // of the stored amount, per month
	UnlimitedFreeEgress bool    `json:"unlimited_free_egress,omitempty"`
	// EgressHardCap: egress beyond the free amount is not sold (fair-use
	// policy), so the plan cannot serve such a profile.
	EgressHardCap bool `json:"egress_hard_cap,omitempty"`

	RetrievalUSDPerGB float64 `json:"retrieval_usd_per_gb,omitempty"`
	PutUSDPer1000     float64 `json:"put_usd_per_1000,omitempty"`
	GetUSDPer1000     float64 `json:"get_usd_per_1000,omitempty"`
	FreePuts          int64   `json:"free_puts,omitempty"`
	FreeGets          int64   `json:"free_gets,omitempty"`
	MinRetentionDays  int     `json:"min_retention_days,omitempty"`
	MinObjectKB       int     `json:"min_object_kb,omitempty"`

	Regions       []string `json:"regions,omitempty"`
	DefaultRegion string   `json:"default_region,omitempty"`
	// EndpointTemplate is the host the user's access keys are sent to. It is
	// empty unless confirmed in the provider's own documentation, in which case
	// the user must paste the endpoint from the provider's console.
	EndpointTemplate  string   `json:"endpoint_template,omitempty"`
	EndpointParams    []string `json:"endpoint_params,omitempty"` // placeholders in the template
	EndpointSourceURL string   `json:"endpoint_source_url,omitempty"`
	EndpointVerified  bool     `json:"endpoint_verified"`
	Port              int      `json:"port,omitempty"` // sftp only

	SignupURL   string `json:"signup_url"`
	KeysURL     string `json:"keys_url"`
	SourceURL   string `json:"source_url"`
	VerifiedAt  string `json:"verified_at"` // YYYY-MM-DD
	Confidence  string `json:"confidence"`  // "official" or "secondary"
	Notes       string `json:"notes"`
	Currency    string `json:"currency"`               // currency the provider lists in
	VATExcluded bool   `json:"vat_excluded,omitempty"` // tax comes on top
	// Unsupported, if non-empty, says why Stowaway will not use the plan. Such
	// plans are kept for price reference and never ranked.
	Unsupported string `json:"unsupported,omitempty"`
	// Risk, if non-empty, says why the plan must not be picked by default.
	Risk string `json:"risk,omitempty"`
}

// Reference is a flat-rate rival used for comparison.
type Reference struct {
	Name       string  `json:"name"`
	MonthlyUSD float64 `json:"monthly_usd"`
	Notes      string  `json:"notes"`
	SourceURL  string  `json:"source_url"`
	VerifiedAt string  `json:"verified_at"`
}

// Catalog is a dated set of plans.
type Catalog struct {
	Version    int                `json:"version"`
	Updated    string             `json:"updated"`
	FX         map[string]float64 `json:"fx"` // USD per unit of currency, as of Updated
	Plans      []Plan             `json:"plans"`
	References []Reference        `json:"references"`
}

// Load returns the catalog built into the binary.
func Load() (*Catalog, error) { return parse(embedded) }

// LoadFile reads and validates a user-supplied catalog.
func LoadFile(path string) (*Catalog, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("pricing: %w", err)
	}
	return parse(b)
}

// Plan looks a plan up by id.
func (c *Catalog) Plan(id string) (Plan, bool) {
	for _, p := range c.Plans {
		if p.ID == id {
			return p, true
		}
	}
	return Plan{}, false
}

func parse(b []byte) (*Catalog, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields() // a misspelt price key must not silently mean "free"
	var c Catalog
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("pricing: bad catalog: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("pricing: bad catalog: trailing data")
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("pricing: bad catalog: %w", err)
	}
	return &c, nil
}

func (c *Catalog) validate() error {
	if len(c.Plans) == 0 {
		return errors.New("no plans")
	}
	seen := map[string]bool{}
	for _, p := range c.Plans {
		if p.ID == "" || seen[p.ID] {
			return fmt.Errorf("plan id %q is empty or duplicated", p.ID)
		}
		seen[p.ID] = true
		if err := p.validate(); err != nil {
			return fmt.Errorf("plan %q: %w", p.ID, err)
		}
	}
	for _, r := range c.References {
		if r.Name == "" || !nonNegative(r.MonthlyUSD) || r.MonthlyUSD == 0 {
			return fmt.Errorf("reference %q: needs a name and a positive price", r.Name)
		}
	}
	return nil
}

func (p Plan) validate() error {
	if p.Provider == "" || p.Name == "" {
		return errors.New("provider and name are required")
	}
	switch p.Backend {
	case "s3", "sftp", "webdav", "rclone":
	default:
		return fmt.Errorf("unknown backend %q", p.Backend)
	}
	switch p.Class {
	case "hot", "cool", "archive":
	default:
		return fmt.Errorf("unknown class %q", p.Class)
	}
	if p.Confidence != "official" && p.Confidence != "secondary" {
		return fmt.Errorf("unknown confidence %q", p.Confidence)
	}
	if !strings.HasPrefix(p.SourceURL, "https://") {
		return errors.New("source_url must be https")
	}
	if _, err := time.Parse(time.DateOnly, p.VerifiedAt); err != nil {
		return fmt.Errorf("verified_at: %w", err)
	}
	for _, v := range []float64{
		p.StorageUSDPerTBMonth, p.BaseMonthlyUSD, p.BillingIncrementGB, p.MinMonthlyUSD, p.FreeStorageGB,
		p.EgressUSDPerGB, p.FreeEgressGB, p.FreeEgressMultiple, p.RetrievalUSDPerGB, p.PutUSDPer1000,
		p.GetUSDPer1000, float64(p.FreePuts), float64(p.FreeGets), float64(p.MinRetentionDays), float64(p.MinObjectKB),
	} {
		if !nonNegative(v) {
			return errors.New("numbers must be finite and not negative")
		}
	}
	if len(p.Tiers) == 0 && p.StorageUSDPerTBMonth == 0 {
		return errors.New("needs a storage rate or tiers")
	}
	if p.EndpointTemplate != "" && (!p.EndpointVerified || !strings.HasPrefix(p.EndpointSourceURL, "https://")) {
		return errors.New("an endpoint_template needs endpoint_verified and an https endpoint_source_url")
	}
	var params []string
	for _, m := range placeholder.FindAllStringSubmatch(p.EndpointTemplate, -1) {
		params = append(params, m[1])
	}
	if !slices.Equal(params, p.EndpointParams) {
		return fmt.Errorf("endpoint_params %v do not match the template's placeholders %v", p.EndpointParams, params)
	}
	for _, u := range []string{p.SignupURL, p.KeysURL} {
		if u != "" && !strings.HasPrefix(u, "https://") {
			return errors.New("signup_url and keys_url must be https")
		}
	}
	if p.Port < 0 || p.Port > 65535 {
		return errors.New("bad port")
	}
	prev := Tier{}
	for _, t := range p.Tiers {
		if !nonNegative(t.CapacityGB) || !nonNegative(t.MonthlyUSD) || t.CapacityGB <= prev.CapacityGB || t.MonthlyUSD < prev.MonthlyUSD {
			return errors.New("tiers must ascend in capacity and not fall in price")
		}
		prev = t
	}
	return nil
}

func nonNegative(v float64) bool { return v >= 0 && !math.IsInf(v, 1) }
