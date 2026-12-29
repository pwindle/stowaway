// Package app is Stowaway without a user interface: configuration, secrets,
// choosing and opening destinations, jobs, and the schedule. The CLI and the
// local web server are both thin layers over it.
package app

import (
	"time"

	"stowaway/internal/pricing"
	"stowaway/internal/repo"
)

// Destination is one configured storage location. Secret values live in the
// secret store, never in the config file.
type Destination struct {
	Name       string            `json:"name"`              // unique, e.g. "hetzner"
	PlanID     string            `json:"plan_id,omitempty"` // pricing plan, if known; used for cost reports
	Type       string            `json:"type"`              // storage backend type
	Params     map[string]string `json:"params,omitempty"`
	SecretKeys []string          `json:"secret_keys,omitempty"` // names of the secrets kept for it
}

// Redundancy spreads the backup over several destinations: any Data of the
// Data+Parity destinations are enough to restore everything. {1,0} is a single
// destination, {1,1} a mirror, {2,1} survives losing any one of three.
type Redundancy struct {
	Data   int `json:"data"`
	Parity int `json:"parity"`
}

// Schedule modes.
const (
	ScheduleManual   = "manual"
	ScheduleInterval = "interval" // every EveryMinutes
	ScheduleDaily    = "daily"    // at At, local time
)

// Schedule says when backups run by themselves.
type Schedule struct {
	Mode         string `json:"mode"`
	EveryMinutes int    `json:"every_minutes,omitempty"`
	At           string `json:"at,omitempty"` // "02:30"
	OnlyOnAC     bool   `json:"only_on_ac,omitempty"`
}

// Limits caps bandwidth. Zero means unlimited.
type Limits struct {
	UploadKBps   int `json:"upload_kbps"`
	DownloadKBps int `json:"download_kbps"`
}

// Notify says how the background service reports problems that need attention.
type Notify struct {
	Desktop bool `json:"desktop"` // default true
	// URL receives a POST with the message as plain text, as ntfy.sh and many
	// chat and monitoring services accept. Empty: off. The message says what
	// kind of problem this computer has, without any details.
	URL string `json:"url,omitempty"`
}

// Values of Config.Updates.
const (
	UpdatesAuto   = "auto"   // install them when nothing is running
	UpdatesNotify = "notify" // only say that there is one
	UpdatesOff    = "off"    // do not look
)

// Config is the complete configuration of one computer.
type Config struct {
	Version           int           `json:"version"`
	RepoID            string        `json:"repo_id,omitempty"`
	Destinations      []Destination `json:"destinations"`
	Redundancy        Redundancy    `json:"redundancy"`
	Copies            []Destination `json:"copies,omitempty"` // complete second backups; see App.AddCopy
	Sources           []string      `json:"sources"`
	Excludes          []string      `json:"excludes,omitempty"`
	NoDefaultExcludes bool          `json:"no_default_excludes,omitempty"`
	IncludeCloudFiles bool          `json:"include_cloud_files,omitempty"`
	Schedule          Schedule      `json:"schedule"`
	Limits            Limits        `json:"limits"`
	Retention         repo.Policy   `json:"retention"`
	TrashDays         int           `json:"trash_days"`                   // grace period before deleted data is really gone; default 7
	VerifyDays        int           `json:"verify_days"`                  // how often a random sample is downloaded and checked; default 7, 0 = never
	RehashDays        int           `json:"rehash_days"`                  // how often every file is re-read even if unchanged; default 30, 0 = never
	VerifyMB          int           `json:"verify_mb"`                    // size of that sample; default 256
	AppendOnly        bool          `json:"append_only"`                  // never forget or prune from this computer
	PriceWatch        bool          `json:"price_watch"`                  // report when another provider becomes clearly cheaper; default true
	MonthlyBudgetUSD  float64       `json:"monthly_budget_usd,omitempty"` // warn above this
	Notify            Notify        `json:"notify"`
	Updates           string        `json:"updates"` // what to do about new versions: UpdatesAuto (default), UpdatesNotify or UpdatesOff
	// RestoreOnly means that this computer only gets files back. It needs no more
	// than read access, and never changes the backup.
	RestoreOnly bool `json:"restore_only,omitempty"`
	// Simple makes the page show only what most people need.
	Simple bool `json:"simple,omitempty"`
	// SecretRef names this configuration's entries in the secret store.
	SecretRef string `json:"secret_ref,omitempty"`
}

// DestinationInput is a destination together with its secrets, as entered by the user.
type DestinationInput struct {
	Destination
	Secrets map[string]string `json:"secrets,omitempty"`
}

// SetupRequest configures this computer.
type SetupRequest struct {
	Destinations []DestinationInput `json:"destinations"`
	Redundancy   Redundancy         `json:"redundancy"`
	// For a new backup set Passphrase. To connect to an existing one set
	// Passphrase or RecoveryKey, and Existing.
	Existing    bool     `json:"existing"`
	Passphrase  string   `json:"passphrase,omitempty"`
	RecoveryKey string   `json:"recovery_key,omitempty"`
	Sources     []string `json:"sources"`
	Excludes    []string `json:"excludes,omitempty"`
	Schedule    Schedule `json:"schedule"`
	// RestoreOnly, with Existing, connects to get files back and nothing else.
	// Sources and Schedule are ignored, and nothing is written to the storage.
	RestoreOnly bool `json:"restore_only,omitempty"`
	// Replace allows this on a computer that is already set up. The backup it
	// was set up with stays where it is, but this computer forgets about it.
	Replace bool `json:"replace,omitempty"`
	// History is the ID of one of the HistoryChoices. "" means DefaultHistory, or
	// KeepHistory with Existing.
	History string `json:"history,omitempty"`
	// Entropy is anything hard to guess, such as a hash of mouse movements. It is
	// mixed into the keys of a new backup, besides the randomness of the system.
	Entropy string `json:"entropy,omitempty"`
	// Simple is Config.Simple.
	Simple bool `json:"simple,omitempty"`
}

// SetupResult is returned once. The recovery key cannot be shown again.
type SetupResult struct {
	RepoID      string `json:"repo_id"`
	RecoveryKey string `json:"recovery_key,omitempty"` // only for a new backup
	Snapshots   int    `json:"snapshots"`              // found in an existing one
}

// RecommendRequest asks for the cheapest suitable storage.
type RecommendRequest struct {
	SizeGB float64        `json:"size_gb"`
	Data   int            `json:"data"`   // default 1
	Parity int            `json:"parity"` // default 0
	Filter pricing.Filter `json:"filter"`
}

// Recommendation is the answer: a pick, the full ranking, and flat-rate rivals.
type Recommendation struct {
	SizeGB      float64             `json:"size_gb"`
	Best        []pricing.Ranked    `json:"best"` // Data+Parity plans, usually one
	MonthlyUSD  float64             `json:"monthly_usd"`
	Why         string              `json:"why"`
	Ranking     []pricing.Ranked    `json:"ranking"`
	References  []pricing.Reference `json:"references"`
	CatalogDate string              `json:"catalog_date"`
}

// Job kinds.
const (
	JobBackup  = "backup"
	JobRestore = "restore"
	JobCheck   = "check"
	JobPrune   = "prune"   // forget by policy, then prune
	JobHeal    = "heal"    // rebuild missing shards on a redundant set
	JobMove    = "move"    // copy everything to other storage and switch to it
	JobReplace = "replace" // rebuild one destination of a redundant set somewhere else
	JobCopy    = "copy"    // bring the second copies up to date
	JobStrip   = "strip"   // take something out of old backups
)

// Job states.
const (
	JobRunning   = "running"
	JobDone      = "done"
	JobPartial   = "partial" // finished, but some files had problems
	JobFailed    = "failed"
	JobCancelled = "cancelled"
)

// Job is one running or finished operation. Only one runs at a time.
type Job struct {
	ID         string        `json:"id"`
	Kind       string        `json:"kind"`
	State      string        `json:"state"`
	Trigger    string        `json:"trigger"` // "user" or "schedule"
	Started    time.Time     `json:"started"`
	Finished   time.Time     `json:"finished,omitzero"`
	Progress   repo.Progress `json:"progress"`
	Summary    string        `json:"summary,omitempty"` // one sentence for people
	Error      string        `json:"error,omitempty"`
	SnapshotID string        `json:"snapshot_id,omitempty"`
	Result     any           `json:"result,omitempty"` // *repo.Snapshot, *repo.RestoreResult, ...
}

// Problem codes in Status.Codes. They are stable.
const (
	ProblemNotConfigured   = "not_configured"
	ProblemVerifyFailed    = "verify_failed"
	ProblemNeverBackedUp   = "never_backed_up"
	ProblemStale           = "stale"
	ProblemLastFailed      = "last_failed"
	ProblemDestinationDown = "destination_down"
	ProblemDegraded        = "degraded"          // a destination missed writes; healing fixes it
	ProblemSuspicious      = "suspicious_change" // most files vanished or changed at once; see App.DismissAlarm
	ProblemVanished        = "backups_vanished"  // something else than Stowaway deleted backups; see App.DismissVanished
	ProblemUnverified      = "unverified"        // no successful verification for a long time
	ProblemCopyDamaged     = "copy_damaged"      // a copy has damage that the main backup could not repair
	ProblemCopyHasMore     = "copy_has_more"     // backups vanished from the main backup, and a copy has them
	ProblemCopyDown        = "copy_down"         // a copy could not be brought up to date
	ProblemCopyStale       = "copy_stale"        // advice: a copy on a drive has not been connected for long
	ProblemPartial         = "partial"
	ProblemPlainSecrets    = "plain_secrets"
	ProblemAlmostFull      = "almost_full" // advice: a storage plan of a fixed size has little room left
	ProblemOverBudget      = "over_budget"
	ProblemCheaper         = "cheaper_available"
)

// Status is the overview shown on the dashboard.
type Status struct {
	Configured bool `json:"configured"`
	// RestoreOnly is Config.RestoreOnly. There is nothing to fix then.
	RestoreOnly bool     `json:"restore_only,omitempty"`
	Simple      bool     `json:"simple"`
	Healthy     bool     `json:"healthy"`
	Problems    []string `json:"problems"` // things the user should act on, most important first
	// Codes names each problem, in the same order, so that a user interface
	// can offer the matching action. See the Problem constants.
	Codes        []string       `json:"problem_codes"`
	Destinations []string       `json:"destinations"`
	Members      []Member       `json:"members"` // the same destinations, with their state
	Copies       []CopyStatus   `json:"copies"`
	Alarm        *Alarm         `json:"alarm,omitempty"` // set with ProblemSuspicious
	Redundancy   Redundancy     `json:"redundancy"`
	LastBackup   *repo.Snapshot `json:"last_backup,omitempty"`
	LastVerified time.Time      `json:"last_verified,omitzero"` // last successful sample check
	NextBackup   time.Time      `json:"next_backup,omitzero"`
	Paused       bool           `json:"paused"`
	Running      *Job           `json:"running,omitempty"`
	Stats        *repo.Stats    `json:"stats,omitempty"` // may be a few minutes old
	StatsTime    time.Time      `json:"stats_time,omitzero"`
	Version      string         `json:"version"`
}

// Alarm names the backups on both sides of a suspicious change.
type Alarm struct {
	Snapshot string `json:"snapshot"` // the first one with the change
	Before   string `json:"before"`   // the last one without it
}

// Member is the state of one destination.
type Member struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	PlanID string `json:"plan_id,omitempty"`
	Down   string `json:"down,omitempty"` // why it could not be used last time
	// Behind means that it lacks data written while it was down. Healing fixes
	// that, and starts by itself once the destination works again.
	Behind bool `json:"behind,omitempty"`
}

// CostReport compares what the user pays with what they could pay.
type CostReport struct {
	StoredGB       float64             `json:"stored_gb"`
	Current        []pricing.Ranked    `json:"current"` // one per destination with a known plan
	CurrentUSD     float64             `json:"current_usd"`
	Copies         []pricing.Ranked    `json:"copies"`     // one per copy with a known plan
	CopiesUSD      float64             `json:"copies_usd"` // not part of CurrentUSD
	Best           []pricing.Ranked    `json:"best"`
	BestUSD        float64             `json:"best_usd"`
	SavingUSD      float64             `json:"saving_usd"`     // per month, by switching
	MoveCostUSD    float64             `json:"move_cost_usd"`  // one-time egress and requests to move
	PaybackMonths  float64             `json:"payback_months"` // 0: at once; -1: switching never pays
	References     []pricing.Reference `json:"references"`
	OverBudget     bool                `json:"over_budget"`
	UnknownPricing []string            `json:"unknown_pricing,omitempty"` // destinations without a plan
}

// ScanResult measures the selected sources before a backup exists.
type ScanResult struct {
	repo.SourceStats
}

// Event is pushed to subscribers.
type Event struct {
	Type string `json:"type"` // "job" (Data: Job) or "status" (Data: Status) or "log" (Data: string)
	Data any    `json:"data"`
}
