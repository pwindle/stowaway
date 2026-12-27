// Package backupapp holds what Stowaway learns from other backup programs on
// this computer: what they back up, and how much old versions would take. The
// packages for each program fill it in. They only read.
package backupapp

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"time"

	"stowaway/internal/repo"
)

// ErrNotFound means that there is no such program here, or that it has no records.
var ErrNotFound = errors.New("was not found on this computer")

// Settings is the selection of another backup program in terms of Stowaway.
type Settings struct {
	Sources  []string `json:"sources"`  // drives or folders
	Excludes []string `json:"excludes"` // folders and file types, as exclude patterns
	// Own are those of Excludes that the program does not come with: the user added them.
	Own []string `json:"own"`
	// What the program itself says it protects; 0 if unknown.
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
	// Notes says what could not be carried over.
	Notes []string `json:"notes"`
}

// NewSettings returns settings without nil lists.
func NewSettings() *Settings {
	return &Settings{Sources: []string{}, Excludes: []string{}, Own: []string{}, Notes: []string{}}
}

// History is what the records of another backup program say about changing
// files. They tell the size of each new version, while Stowaway stores only its
// changed parts, compressed. So the figures are what old versions take at most.
type History struct {
	Since       time.Time `json:"since"`         // the first backup in the records
	Bytes       int64     `json:"bytes"`         // the current version of everything, each content once
	MonthBytes  int64     `json:"month_bytes"`   // uploaded in the last 30 days
	OldVersions []int64   `json:"old_versions"`  // what each policy would keep besides the current versions
	Folders     []Folder  `json:"folders"`       // where the most old versions come from, by the last policy
	FoldersFor  int       `json:"folders_index"` // the index of that policy
	LogBytes    int64     `json:"log_bytes"`     // how much there was to read
}

// Folder is a source of old versions.
type Folder struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

const (
	folderDepth = 6 // of the folders reported, counting the drive
	maxFolders  = 12
)

// keeper answers whether a policy still keeps something that existed from one
// time until another.
type keeper struct {
	within int64   // everything that existed after this
	at     []int64 // times of the backups kept besides, ascending
}

func newKeeper(p repo.Policy, now time.Time) keeper {
	k := keeper{within: now.Add(-max(p.Within, time.Duration(max(p.Hourly, 0))*time.Hour)).Unix()}
	if p.IsZero() {
		k.within = 0
	}
	const day = 24 * time.Hour
	for _, r := range []struct {
		n     int
		every time.Duration
	}{{p.Daily, day}, {p.Weekly, 7 * day}, {p.Monthly, 365 * day / 12}, {p.Yearly, 365 * day}} {
		n := r.n
		if n < 0 {
			n = int(20 * 365 * day / r.every)
		}
		for i := range n {
			k.at = append(k.at, now.Add(-time.Duration(i)*r.every).Unix())
		}
	}
	slices.Sort(k.at)
	return k
}

func (k keeper) keeps(from, until int64) bool {
	if until > k.within {
		return true
	}
	i, _ := slices.BinarySearch(k.at, from)
	return i < len(k.at) && k.at[i] < until
}

// Tally adds up old versions by what each policy would keep.
type Tally struct {
	History
	keepers []keeper
	folders map[string]int64
}

func NewTally(policies []repo.Policy, now time.Time) *Tally {
	t := &Tally{
		History: History{OldVersions: make([]int64, len(policies)), Folders: []Folder{}, FoldersFor: len(policies) - 1},
		folders: map[string]int64{},
	}
	for _, p := range policies {
		t.keepers = append(t.keepers, newKeeper(p, now))
	}
	return t
}

// Retire counts a version of a file in folder that was current from one time
// until another, in Unix seconds.
func (t *Tally) Retire(from, until, size int64, folder string) {
	if size == 0 {
		return
	}
	for i, k := range t.keepers {
		if k.keeps(from, until) {
			t.OldVersions[i] += size
			if i == t.FoldersFor {
				t.folders[folder] += size
			}
		}
	}
}

// Finish returns the result with the folders that have the most old versions.
func (t *Tally) Finish() *History {
	for path, n := range t.folders {
		t.Folders = append(t.Folders, Folder{path, n})
	}
	slices.SortFunc(t.Folders, func(a, b Folder) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), strings.Compare(a.Path, b.Path))
	})
	t.Folders = t.Folders[:min(len(t.Folders), maxFolders)]
	return &t.History
}

// FolderOf shortens the path of a file to the first few folders.
func FolderOf[T string | []byte](path T) T {
	depth, end := 0, 0
	for i := range len(path) {
		if path[i] == '\\' || path[i] == '/' {
			depth, end = depth+1, i
			if depth == folderDepth {
				break
			}
		}
	}
	return path[:end]
}

// Outer returns the folders of list that are not inside another one of it.
func Outer(list []string) []string {
	out := []string{}
	for i, dir := range list {
		if !slices.ContainsFunc(list, func(o string) bool { return !Same(o, dir) && Inside(dir, o) }) &&
			!slices.ContainsFunc(list[:i], func(o string) bool { return Same(o, dir) }) {
			out = append(out, dir)
		}
	}
	return out
}

// Same reports whether two paths of folders are the same, whatever their case.
func Same(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(a, `\/`), strings.TrimRight(b, `\/`))
}

// Inside reports whether a path is dir or in it, whatever the case.
func Inside(path, dir string) bool {
	path, dir = strings.TrimRight(path, `\/`)+"/", strings.TrimRight(dir, `\/`)+"/"
	path, dir = strings.ReplaceAll(path, `\`, "/"), strings.ReplaceAll(dir, `\`, "/")
	return len(path) >= len(dir) && strings.EqualFold(path[:len(dir)], dir)
}
