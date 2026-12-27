// Package backblaze reads what the Backblaze client on this computer was told
// to back up, and what its logs say about how much old versions add. It only
// reads, and it never touches the account settings next to them.
package backblaze

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"stowaway/internal/backupapp"
)

// ErrNotFound means that there is no Backblaze client here.
var ErrNotFound = fmt.Errorf("the Backblaze app %w", backupapp.ErrNotFound)

// DefaultDir is where the Backblaze client keeps its data, or "" on systems
// where importing is not supported.
func DefaultDir() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	root := os.Getenv("ProgramData")
	if root == "" {
		root = `C:\ProgramData`
	}
	return filepath.Join(root, "Backblaze", "bzdata")
}

// info is the part of bzinfo.xml that matters here. The account name is in the
// same file and is left alone.
type info struct {
	Drives []struct {
		Path string `xml:"mountPointPath,attr"`
	} `xml:"hard_drives_to_backup>bzvolume"`
	Filters []filter `xml:"do_backup>bzdirfilter"`
	Types   struct {
		List string `xml:"excludefiletypes,attr"`
	} `xml:"globalexcludes"`
}

type filter struct {
	Dir   string `xml:"dir,attr"`
	Which string `xml:"whichfiles,attr"`
}

// What Backblaze leaves out until the user changes it, on every drive.
var (
	defaultFolders = []string{
		`\$recycle.bin\`, `\$recycler\`, `\recycler\`, `\i386\`, `\msocache\`, `\program files\`, `\program files (x86)\`, `\windows\`,
		`\users\all users\microsoft\`, `\users\all users\microsoft help\`,
	}
	defaultTypes = strings.Split("wab~,vmc,vhd,vhdx,vdi,vo1,vo2,vsv,vud,iso,dmg,sparseimage,sys,cab,exe,msi,dll,dl_,wim,ost,o,qtch,log,ithmb,"+
		"vmdk,vmem,vmsd,vmsn,vmss,vmx,vmxf,menudata,appicon,appinfo,pva,pvs,pvi,pvm,fdd,hds,drk,mem,nvram,hdd", ",")
)

// Load reads the settings in dir. exists reports whether a folder is there; it
// spares the user rules about folders that are long gone.
func Load(dir string, exists func(path string) bool) (*backupapp.Settings, error) {
	if dir == "" {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(filepath.Join(dir, "bzinfo.xml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var in info
	if err := xml.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("reading the settings of Backblaze: %w", err)
	}
	s := backupapp.NewSettings()
	for _, d := range in.Drives {
		if p := drive(d.Path); p != "" && !slices.Contains(s.Sources, p) {
			s.Sources = append(s.Sources, p)
		}
	}
	if len(s.Sources) == 0 {
		return nil, errors.New("the settings of Backblaze name no drive to back up")
	}

	under := func(dir, parent string) bool { return strings.HasPrefix(strings.ToLower(dir), strings.ToLower(parent)) }
	var none, all []string
	gone := 0
	for _, f := range in.Filters {
		dir := strings.TrimRight(f.Dir, `\`) + `\`
		if !slices.ContainsFunc(s.Sources, func(src string) bool { return under(dir, src) }) {
			continue // the drive is not backed up anyway
		}
		switch {
		case f.Which == "all":
			all = append(all, dir)
		case f.Which != "none":
			s.Notes = append(s.Notes, fmt.Sprintf("The rule %q for %s is not known and was left out.", f.Which, dir))
		case slices.ContainsFunc(s.Sources, func(src string) bool { return strings.EqualFold(dir, src) }):
			s.Notes = append(s.Notes, "Backblaze leaves out all of "+dir+" by default; check the folders to back up.")
		case !exists(dir):
			gone++
		default:
			none = append(none, dir)
		}
	}
	slices.Sort(none)
	for _, dir := range none {
		if !slices.ContainsFunc(s.Excludes, func(e string) bool { return under(dir, e) }) {
			s.Excludes = append(s.Excludes, dir)
			if !slices.Contains(defaultFolders, strings.ToLower(dir[2:])) {
				s.Own = append(s.Own, dir)
			}
		}
	}
	for _, dir := range all {
		if slices.ContainsFunc(s.Excludes, func(e string) bool { return under(dir, e) }) {
			s.Notes = append(s.Notes, "Backblaze backs up "+dir+" although a folder around it is left out. Stowaway cannot do that; narrow the outer rule if you need it.")
		}
	}
	if gone > 0 {
		s.Notes = append(s.Notes, fmt.Sprintf("%d rules are about folders that no longer exist and were left out.", gone))
	}
	for t := range strings.SplitSeq(in.Types.List, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), ".")
		if t == "" || strings.ContainsAny(t, `*?/\:`) {
			continue
		}
		s.Excludes = append(s.Excludes, "*."+t)
		if !slices.Contains(defaultTypes, strings.ToLower(t)) {
			s.Own = append(s.Own, "*."+t)
		}
	}
	s.Files, s.Bytes = selected(dir)
	return s, nil
}

// drive returns `C:\` for the ways to write it, or "".
func drive(p string) string {
	if len(p) < 2 || p[1] != ':' || p[0]|0x20 < 'a' || p[0]|0x20 > 'z' {
		return ""
	}
	return strings.ToUpper(p[:1]) + `:\`
}

// selected reads how much Backblaze protects.
func selected(dir string) (files, bytes int64) {
	b, err := os.ReadFile(filepath.Join(dir, "bzreports", "bzstat_totalbackup.xml"))
	if err != nil {
		return 0, 0
	}
	var t struct {
		Totals struct {
			Files string `xml:"totnumfilesforbackup,attr"`
			Bytes string `xml:"totnumbytesforbackup,attr"`
		} `xml:"totals"`
	}
	if xml.Unmarshal(b, &t) != nil {
		return 0, 0
	}
	files, _ = strconv.ParseInt(t.Totals.Files, 10, 64)
	bytes, _ = strconv.ParseInt(t.Totals.Bytes, 10, 64)
	return files, bytes
}
