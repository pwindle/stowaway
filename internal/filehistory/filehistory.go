// Package filehistory reads what the File History of Windows was told to back
// up, and what its drive says about how often files change. It only reads.
//
// The settings are in Config1.xml (Config2.xml is a second copy). The drive has
// every version of a file under its old path, with the time in the name:
// Data\C\Users\me\Documents\letter (2026_05_04 10_00_01 UTC).docx
package filehistory

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

// ErrNotFound means that File History was never set up here.
var ErrNotFound = fmt.Errorf("File History %w", backupapp.ErrNotFound)

// ErrNoDrive means that the drive with the versions is not connected.
var ErrNoDrive = errors.New("the drive that File History saves to is not connected")

// DefaultDir is where File History keeps its settings, or "" if there can be none.
func DefaultDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if runtime.GOOS != "windows" || base == "" {
		return ""
	}
	return filepath.Join(base, "Microsoft", "Windows", "FileHistory", "Configuration")
}

type config struct {
	XMLName   xml.Name `xml:"DataProtectionUserConfig"`
	Libraries []struct {
		Name    string   `xml:"LibraryName"`
		Folders []string `xml:"Folder"`
	} `xml:"Library"`
	Folders          []string `xml:"UserFolder"`
	FolderExcludes   []string `xml:"FolderExclude"`
	LibraryExcludes  []string `xml:"LibraryExclude"`
	TargetURL        string   `xml:"Target>TargetUrl"`
	TargetVolumePath string   `xml:"Target>TargetVolumePath"`
	TargetStore      string   `xml:"Target>TargetBackupStorePath"`
}

func read(dir string) (*config, error) {
	if dir == "" {
		return nil, ErrNotFound
	}
	var first error
	for _, name := range []string{"Config1.xml", "Config2.xml"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		c := &config{}
		if err == nil {
			err = xml.Unmarshal(bytes.TrimPrefix(b, []byte("\ufeff")), c)
		}
		if err == nil {
			return c, nil
		}
		if first == nil && !errors.Is(err, fs.ErrNotExist) {
			first = fmt.Errorf("reading the settings of File History: %w", err)
		}
	}
	if first != nil {
		return nil, first
	}
	return nil, ErrNotFound
}

// Load reads the settings in dir. exists reports whether a folder is there.
func Load(dir string, exists func(path string) bool) (*backupapp.Settings, error) {
	c, err := read(dir)
	if err != nil {
		return nil, err
	}
	s := backupapp.NewSettings()
	var folders, out []string
	for _, l := range c.Libraries {
		if slices.Contains(c.LibraryExcludes, l.Name) {
			out = append(out, l.Folders...)
		} else {
			folders = append(folders, l.Folders...)
		}
	}
	folders = append(folders, c.Folders...)
	folders = slices.DeleteFunc(folders, func(dir string) bool { return !filepath.IsAbs(dir) || slices.Contains(c.FolderExcludes, dir) })
	gone := 0
	for _, dir := range backupapp.Outer(folders) {
		if exists(dir) {
			s.Sources = append(s.Sources, dir)
		} else {
			gone++
		}
	}
	if len(s.Sources) == 0 {
		return nil, errors.New("the settings of File History name no folder that is still there")
	}
	if gone > 0 {
		s.Notes = append(s.Notes, fmt.Sprintf("Folders of File History that no longer exist were left out: %d.", gone))
	}
	for _, dir := range backupapp.Outer(append(out, c.FolderExcludes...)) {
		// A library that is left out may share a folder with one that is not.
		inUse := slices.ContainsFunc(s.Sources, func(src string) bool { return backupapp.Inside(src, dir) })
		if filepath.IsAbs(dir) && exists(dir) && !inUse && slices.ContainsFunc(s.Sources, func(src string) bool { return backupapp.Inside(dir, src) }) {
			s.Excludes = append(s.Excludes, strings.TrimRight(dir, `\/`)+string(filepath.Separator))
		}
	}
	s.Own = slices.Clone(s.Excludes)
	return s, nil
}

// store finds the folder with the versions.
func store(c *config) (string, error) {
	rel := strings.Trim(filepath.FromSlash(c.TargetStore), `\/`)
	if rel == "" || !filepath.IsLocal(rel) {
		return "", ErrNoDrive
	}
	for _, root := range []string{c.TargetURL, c.TargetVolumePath} { // the drive may have got another letter
		if root == "" {
			continue
		}
		root = strings.TrimRight(root, `\/`) + string(filepath.Separator)
		for _, dir := range []string{root + "FileHistory" + string(filepath.Separator) + rel, root + rel} {
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return dir, nil
			}
		}
	}
	return "", ErrNoDrive
}

// Store returns the folder with the versions, or ErrNoDrive.
func Store(dir string) (string, error) {
	c, err := read(dir)
	if err != nil {
		return "", err
	}
	return store(c)
}

var stamp = regexp.MustCompile(`^(.*) \((\d{4}_\d\d_\d\d \d\d_\d\d_\d\d) UTC\)(\.[^.]*)?$`)

// original takes the time out of the name of a version.
func original(name string) (string, time.Time, bool) {
	m := stamp.FindStringSubmatch(name)
	if m == nil {
		return name, time.Time{}, false
	}
	t, err := time.Parse("2006_01_02 15_04_05", m[2])
	return m[1] + m[3], t, err == nil
}

type version struct{ t, size int64 }

// ReadHistory measures the versions on the drive of File History. excluded says
// which files the new backup will not contain; nil: none. It has to look through
// the whole drive, which can take minutes. progress may be nil; the total is
// not known beforehand.
func ReadHistory(ctx context.Context, dir string, excluded func(file string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error) {
	root, err := Store(dir)
	if err != nil {
		return nil, err
	}
	tally := backupapp.NewTally(policies, now)
	month := now.Add(-30 * 24 * time.Hour).Unix()
	first := now.Unix()
	var walk func(dir, from string) error
	// from is the folder that dir has the versions of, or "" if it cannot be told
	walk = func(dir, from string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		list, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		files := map[string][]version{}
		names := map[string]string{} // as it was last written
		for _, e := range list {
			if e.IsDir() {
				next := ""
				if from != "" {
					next = filepath.Join(from, e.Name())
				}
				if err := walk(filepath.Join(dir, e.Name()), next); err != nil {
					return err
				}
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			tally.LogBytes += info.Size()
			name, t, ok := original(e.Name())
			if !ok {
				t = info.ModTime()
			}
			if from != "" && excluded != nil && excluded(filepath.Join(from, name)) {
				continue
			}
			key := strings.ToLower(name)
			names[key] = name
			files[key] = append(files[key], version{t.Unix(), info.Size()})
		}
		if progress != nil {
			progress(tally.LogBytes, 0)
		}
		if len(files) == 0 {
			return nil
		}
		here := present(from)
		for key, versions := range files {
			slices.SortFunc(versions, func(a, b version) int { return int(a.t - b.t) })
			folder := ""
			if from != "" {
				folder = backupapp.FolderOf(filepath.Join(from, names[key]))
			}
			for i, v := range versions {
				first = min(first, v.t)
				if v.t > month {
					tally.MonthBytes += v.size
				}
				switch {
				case i+1 < len(versions):
					tally.Retire(v.t, versions[i+1].t, v.size, folder)
				case here != nil && !here[key]:
					// Deleted, and File History does not say in the names when: perhaps today.
					tally.Retire(v.t, now.Unix(), v.size, folder)
				default:
					tally.Bytes += v.size
				}
			}
		}
		return nil
	}
	tops, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("reading the drive of File History: %w", err)
	}
	for _, e := range tops {
		if !e.IsDir() {
			continue
		}
		from := ""
		if n := e.Name(); len(n) == 1 && n[0]|0x20 >= 'a' && n[0]|0x20 <= 'z' {
			from = strings.ToUpper(n) + `:\`
		}
		if err := walk(filepath.Join(root, e.Name()), from); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("reading the drive of File History: %w", err)
		}
	}
	tally.Since = time.Unix(first, 0).UTC()
	return tally.Finish(), nil
}

// present lists the files that are in a folder now, or returns nil if that
// cannot be told, for example because the drive is not there.
func present(dir string) map[string]bool {
	if dir == "" {
		return nil
	}
	out := map[string]bool{}
	list, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(filepath.VolumeName(dir) + string(filepath.Separator)); err == nil {
			return out
		}
		return nil
	}
	if err != nil {
		return nil
	}
	for _, e := range list {
		out[strings.ToLower(e.Name())] = true
	}
	return out
}
