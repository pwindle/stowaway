// Package repo is the backup engine: it turns directory trees into encrypted,
// deduplicated packs on any storage.Backend, and back again.
//
// docs/FORMAT.md describes the on-disk format. The rules that keep data safe:
//
//   - Objects are written in dependency order: packs, then the index that lists
//     them, then the snapshot that needs them. A crash leaves garbage, never a
//     snapshot with missing data.
//   - Nothing is deleted in one step. Prune moves packs to the trash first and
//     deletes them in a later run, after a grace period, and only if no snapshot
//     needs them by then.
//   - Every byte read back is authenticated before it is used.
package repo

import (
	"errors"
	"fmt"
	"time"

	"stowaway/internal/crypto"
)

// Version is recorded in snapshots. The release tool sets it; it never changes
// while running.
var Version = "0.3.2"

var (
	// ErrNoRepository means the destination holds no Stowaway repository.
	ErrNoRepository = errors.New("no Stowaway backup found at this destination")
	// ErrExists means Init found a repository already there.
	ErrExists = errors.New("this destination already holds a Stowaway backup")
	// ErrNotFound means a snapshot or a path inside one does not exist.
	ErrNotFound = errors.New("not found")
)

// LockedError means another process is using the repository in a way that
// conflicts with the requested operation.
type LockedError struct {
	Host  string
	PID   int
	Since time.Time
	Kind  string // "backup" or "exclusive"
}

func (e *LockedError) Error() string {
	return fmt.Sprintf("the repository is in use by %s (process %d, %s, since %s)",
		e.Host, e.PID, e.Kind, e.Since.Local().Format("2006-01-02 15:04"))
}

// Unlock holds the secret that opens a repository. Set exactly one field.
type Unlock struct {
	Passphrase   string
	RecoveryKey  string
	DeviceSecret string // from Repo.AddDevice or Repo.LocalDevice, kept in the OS keychain
}

// InitOptions configures a new repository.
type InitOptions struct {
	// Entropy is mixed into the new keys, besides the randomness of the system.
	Entropy    []byte
	Passphrase string
	Label      string     // describes the passphrase slot, e.g. "main passphrase"
	KDF        crypto.KDF // zero value: crypto.DefaultKDF
	PackSize   int        // target pack size in bytes; 0: 32 MiB
	CacheDir   string     // local cache; "" disables caching
}

// OpenOptions configures access to an existing repository.
type OpenOptions struct {
	Unlock   Unlock
	CacheDir string // local cache; "" disables caching
	// OnWarning receives problems that do not stop the operation. May be nil.
	OnWarning func(msg string)
	// ReadOnly says that the storage is a copy that somebody else keeps up to
	// date. Nothing is repaired there, and the local cache is not tidied by it.
	ReadOnly bool
	// OnVanish learns of snapshots that something else than Stowaway deleted.
	OnVanish func(Vanished)
}

// KeyInfo describes one way to unlock the repository.
type KeyInfo struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // crypto.SlotPassphrase, SlotRecovery, SlotDevice
	Label   string    `json:"label"`
	Created time.Time `json:"created"`
	Current bool      `json:"current"`           // this session was unlocked with it
	Damaged bool      `json:"damaged,omitempty"` // it no longer opens the backup; remove it and add a new one
}

// Progress is a point-in-time report. Totals are zero until they are known.
type Progress struct {
	Phase         string `json:"phase"` // "scanning", "backing up", "restoring", "checking", "pruning", ...
	FilesDone     int64  `json:"files_done"`
	FilesTotal    int64  `json:"files_total"`
	BytesDone     int64  `json:"bytes_done"`
	BytesTotal    int64  `json:"bytes_total"`
	BytesUploaded int64  `json:"bytes_uploaded"`
	Current       string `json:"current"`
	Errors        int64  `json:"errors"`
}

// BackupOptions configures Repo.Backup.
type BackupOptions struct {
	Sources           []string // absolute paths of files or directories
	Excludes          []string // patterns, see excludes.go
	NoDefaultExcludes bool
	IncludeCloudFiles bool // also download and back up online-only OneDrive etc. files
	ForceRehash       bool // read every file even if it looks unchanged
	DryRun            bool // scan and compare, upload nothing, return a snapshot without ID
	Host              string
	Tags              []string
	Readers           int // concurrent file readers; 0: chosen automatically
	Uploads           int // concurrent uploads; 0: 4

	Progress func(Progress)               // called a few times per second; may be nil
	OnError  func(path string, err error) // a file could not be read; the backup continues
	OnSkip   func(path, reason string)    // an entry was excluded; may be nil
	// Tables speeds up MeasureUsage. Nothing else uses it.
	Tables *FileTables
}

// FileError is a file that could not be backed up.
type FileError struct {
	Path  string `json:"path"`
	Error string `json:"error"`
	// Stale means the version from the previous backup was kept instead.
	Stale bool `json:"stale,omitempty"`
}

// SnapshotStats summarises one backup run.
type SnapshotStats struct {
	Files          int64         `json:"files"`
	Dirs           int64         `json:"dirs"`
	Bytes          int64         `json:"bytes"` // logical size of all files in the snapshot
	FilesNew       int64         `json:"files_new"`
	FilesChanged   int64         `json:"files_changed"`
	FilesUnchanged int64         `json:"files_unchanged"`
	Excluded       int64         `json:"excluded"`
	Errors         int64         `json:"errors"`
	BytesNew       int64         `json:"bytes_new"`      // unique new data before compression
	BytesUploaded  int64         `json:"bytes_uploaded"` // what was actually sent
	Duration       time.Duration `json:"duration_ns"`

	// Documents, photos, and other files that people make themselves. Ransomware
	// goes for these, and among all files of a computer they are few.
	Personal        int64 `json:"personal,omitempty"`
	PersonalNew     int64 `json:"personal_new,omitempty"`
	PersonalChanged int64 `json:"personal_changed,omitempty"`
	// Silent counts those that changed although nothing wrote to them.
	Silent int64 `json:"silent,omitempty"`

	Sources []SourceStat `json:"sources,omitempty"`
}

// SourceStat counts the files of one source.
type SourceStat struct {
	Path    string `json:"path"`
	Files   int64  `json:"files"`
	New     int64  `json:"new"`
	Changed int64  `json:"changed"`
}

// Snapshot is the state of the sources at one moment.
type Snapshot struct {
	ID       string        `json:"id"`
	Time     time.Time     `json:"time"`
	Host     string        `json:"host"`
	User     string        `json:"user,omitempty"`
	OS       string        `json:"os"`
	Sources  []string      `json:"sources"`
	Excludes []string      `json:"excludes,omitempty"`
	Tags     []string      `json:"tags,omitempty"`
	Pinned   bool          `json:"pinned,omitempty"` // kept until somebody deletes it by hand; see Repo.Pin
	Tree     crypto.ID     `json:"tree"`
	Parent   string        `json:"parent,omitempty"`
	Stats    SnapshotStats `json:"stats"`
	Errors   []FileError   `json:"errors,omitempty"` // the first 1000
	Silent   []string      `json:"silent,omitempty"` // see SnapshotStats.Silent, the first 1000
	Version  string        `json:"version"`
}

// Partial reports whether some files could not be read.
func (s *Snapshot) Partial() bool { return s.Stats.Errors > 0 }

// Entry types.
const (
	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
	TypeOther   = "other" // device, socket, ...: recorded, not restorable
)

// Entry is a file or directory inside a snapshot. Paths are slash-separated and
// absolute: C:\Users\me is "/C/Users/me", and /home/me is "/home/me".
type Entry struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Type       string    `json:"type"`
	Size       int64     `json:"size"`
	ModTime    time.Time `json:"mod_time"`
	Mode       uint32    `json:"mode"`
	LinkTarget string    `json:"link_target,omitempty"`
	Stale      bool      `json:"stale,omitempty"` // kept from an earlier backup, see FileError
}

// FileVersion is one distinct version of a file across snapshots.
type FileVersion struct {
	SnapshotID string    `json:"snapshot_id"` // the oldest snapshot holding this version
	Time       time.Time `json:"time"`        // of that snapshot
	LastSeen   time.Time `json:"last_seen"`   // of the newest snapshot holding it
	Entry      Entry     `json:"entry"`
}

// Overwrite modes for RestoreOptions.
const (
	OverwriteNever   = "never"   // keep every existing file (default)
	OverwriteChanged = "changed" // replace files whose size or time differ
	OverwriteAlways  = "always"
)

// RestoreOptions configures Repo.Restore.
type RestoreOptions struct {
	SnapshotID string   // full ID, unique prefix, or "latest"
	Paths      []string // snapshot paths to restore; empty: everything
	// Target is the directory to restore into; the snapshot path is recreated
	// below it. "" restores to the original locations.
	Target    string
	Overwrite string
	DryRun    bool
	Downloads int // concurrent downloads; 0: 4
	Progress  func(Progress)
	OnError   func(path string, err error)
}

// RestoreResult summarises a restore. Every restored byte was authenticated.
type RestoreResult struct {
	Files           int64       `json:"files"`
	Dirs            int64       `json:"dirs"`
	Bytes           int64       `json:"bytes"`
	Skipped         int64       `json:"skipped"` // already there and not to be overwritten
	Errors          []FileError `json:"errors,omitempty"`
	BytesDownloaded int64       `json:"bytes_downloaded"`
	// Stale counts files that could not be read when this snapshot was made. What
	// was restored is their version from an earlier one.
	Stale      int64         `json:"stale,omitempty"`
	StaleFiles []string      `json:"stale_files,omitempty"` // the first 1000
	Duration   time.Duration `json:"duration_ns"`
}

// Policy says which snapshots Forget keeps. A snapshot is kept if any rule
// keeps it. Where a rule keeps an incomplete snapshot, it also keeps the complete
// one before it. The newest snapshot, the newest complete one, and pinned ones
// always stay. A negative count means no limit.
type Policy struct {
	// Within keeps everything that was the newest version at some moment of this
	// period, so that whatever is lost today can be had back for that long.
	Within  time.Duration `json:"within_ns,omitempty"`
	Last    int           `json:"last,omitempty"`
	Hourly  int           `json:"hourly,omitempty"`
	Daily   int           `json:"daily,omitempty"`
	Weekly  int           `json:"weekly,omitempty"`
	Monthly int           `json:"monthly,omitempty"`
	Yearly  int           `json:"yearly,omitempty"`
	Tags    []string      `json:"tags,omitempty"` // always keep snapshots with one of these tags
}

// DefaultPolicy keeps two days of everything, a month of dailies, a quarter of
// weeklies, two years of monthlies, and ten yearlies.
var DefaultPolicy = Policy{Within: 48 * time.Hour, Daily: 30, Weekly: 13, Monthly: 24, Yearly: 10}

// IsZero reports whether the policy has no rules, which means "keep everything".
func (p Policy) IsZero() bool {
	return p.Within == 0 && p.Last == 0 && p.Hourly == 0 && p.Daily == 0 && p.Weekly == 0 &&
		p.Monthly == 0 && p.Yearly == 0 && len(p.Tags) == 0
}

// ForgetOptions configures Repo.Forget.
type ForgetOptions struct {
	// Host limits it to the snapshots of one computer. Others that share the
	// repository may want to keep theirs longer. "" means all computers.
	Host   string
	DryRun bool
}

// ForgetResult lists what a policy decided.
type ForgetResult struct {
	Keep   []Snapshot `json:"keep"`
	Remove []Snapshot `json:"remove"`
}

// PruneOptions configures Repo.Prune.
type PruneOptions struct {
	DryRun bool
	// Grace is how long packs stay in the trash; 0: 7 days, the minimum is
	// 24 hours. During it, deleted data can still be recovered.
	Grace time.Duration
	// MinRetention is the provider's minimum storage duration. Deleting a pack
	// sooner saves nothing, so prune leaves it in the trash until then.
	MinRetention time.Duration
	// Provider prices in USD, used to decide whether rewriting a half-empty
	// pack pays for itself within a year. Zero prices mean "free".
	StorageUSDPerGBMonth float64
	EgressUSDPerGB       float64
	MaxRepackBytes       int64 // 0: 10 GiB per run
	Progress             func(Progress)
}

// PruneResult summarises a prune.
type PruneResult struct {
	LivePacks      int   `json:"live_packs"`
	LiveBytes      int64 `json:"live_bytes"`
	TrashedPacks   int   `json:"trashed_packs"` // newly moved to the trash
	TrashedBytes   int64 `json:"trashed_bytes"`
	RepackedPacks  int   `json:"repacked_packs"`
	RepackedBytes  int64 `json:"repacked_bytes"`
	DeletedPacks   int   `json:"deleted_packs"` // physically deleted
	DeletedBytes   int64 `json:"deleted_bytes"`
	RecoveredPacks int   `json:"recovered_packs"` // taken back out of the trash
	PendingPacks   int   `json:"pending_packs"`   // still in the trash afterwards
	PendingBytes   int64 `json:"pending_bytes"`
}

// CheckOptions configures Repo.Check.
type CheckOptions struct {
	// ReadData downloads and authenticates pack contents, not just structure.
	ReadData bool
	// SampleBytes limits ReadData to a random sample of about this size.
	SampleBytes int64
	Progress    func(Progress)
}

// CheckResult reports the health of the repository.
type CheckResult struct {
	Snapshots    int           `json:"snapshots"`
	Packs        int           `json:"packs"`
	PacksRead    int           `json:"packs_read"`
	BytesRead    int64         `json:"bytes_read"`
	Blobs        int           `json:"blobs"`
	OrphanPacks  int           `json:"orphan_packs"`       // harmless leftovers of interrupted backups
	Problems     []string      `json:"problems"`           // empty means healthy
	Repaired     []string      `json:"repaired,omitempty"` // what was wrong and is not any more
	DamagedFiles []string      `json:"damaged_files,omitempty"`
	Duration     time.Duration `json:"duration_ns"`
}

// OK reports whether no problems were found.
func (c *CheckResult) OK() bool { return len(c.Problems) == 0 }

// Stats describes what the repository occupies at the provider.
type Stats struct {
	Snapshots    int   `json:"snapshots"`
	Packs        int   `json:"packs"`
	Blobs        int   `json:"blobs"`
	StoredBytes  int64 `json:"stored_bytes"`  // packs in use, as billed
	TrashBytes   int64 `json:"trash_bytes"`   // waiting to be deleted, still billed
	UniqueBytes  int64 `json:"unique_bytes"`  // before compression, after deduplication
	LogicalBytes int64 `json:"logical_bytes"` // sum over all snapshots
}

// DiffEntry is one difference between two snapshots.
type DiffEntry struct {
	Path   string `json:"path"`
	Change string `json:"change"` // "added", "removed", "modified", "metadata"
	Type   string `json:"type"`
	Size   int64  `json:"size"` // new size, or old size if removed
}
