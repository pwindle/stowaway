package repo

import (
	"cmp"
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// GroupUsage is how much of the sources belongs to one ExcludeGroup.
type GroupUsage struct {
	ExcludeGroup
	LeftOut bool  `json:"left_out"` // the excludes name this group
	Files   int64 `json:"files"`    // without what the group keeps
	Bytes   int64 `json:"bytes"`
	// Kept counts what stays in the backup although it is in a folder of the group.
	Kept      int64 `json:"kept"`
	KeptBytes int64 `json:"kept_bytes"`
	// Personal counts what is in the group but looks like the user's own work,
	// see FileUsage.Why. PersonalFiles are the foremost of that.
	Personal      int64       `json:"personal"`
	PersonalFiles []FileUsage `json:"personal_files,omitempty"`
}

// FolderUsage is a folder that holds much of what would be backed up.
type FolderUsage struct {
	Path  string `json:"path"` // native
	Files int64  `json:"files"`
	Bytes int64  `json:"bytes"` // without larger folders inside it, which are listed themselves
}

// Usage says where the space in the sources goes.
type Usage struct {
	Files       int64         `json:"files"` // what a backup would hold
	Bytes       int64         `json:"bytes"`
	Errors      int64         `json:"errors"`
	Groups      []GroupUsage  `json:"groups"`      // of ExcludeGroups, whether left out or not
	Suggestions []Suggestion  `json:"suggestions"` // what else belongs to a group, largest first
	Folders     []FolderUsage `json:"folders"`     // largest first
	// Restless are large files that are not new but changed lately. Each of their
	// versions takes space, so a long history of them can cost more than the files.
	Restless []FileUsage `json:"restless"`
}

// usage of one folder and everything in it.
type usageNode struct {
	files, bytes         int64
	restFiles, restBytes int64 // outside of folders that are listed themselves
}

const (
	shownPersonal = 8
	restlessTime  = 7 * 24 * time.Hour
	usedDiskTime  = 30 * 24 * time.Hour
)

// place is what is known about a folder while the sources are measured.
type place struct {
	scope
	own   []*listing // what the groups said about the folder above
	group int        // the index of the group that it belongs to, or the number of groups
	out   bool       // it is in a group that is left out
	gsift *keepSet   // what that group keeps, to be looked for in here
	kept  int        // the index of the group that keeps it, plus one
	saved bool       // it is the folder of a saved game, or in one
	known bool       // it is in a database that is counted as one thing
	root  bool       // it is a source itself, which is backed up even with a marker in it
}

// testMarkersFirst makes MeasureUsage look for markers in every folder, as a
// backup does, which is slower but must lead to the same.
var testMarkersFirst bool

// MeasureUsage finds out what takes the space, so that somebody can decide what
// to leave out. Groups are measured even if the excludes name them. Folders
// under least bytes are not listed by themselves.
func MeasureUsage(ctx context.Context, o BackupOptions, least int64) (*Usage, error) {
	_, sources, err := planSources(o.Sources)
	if err != nil {
		return nil, err
	}
	u := &Usage{Folders: []FolderUsage{}, Restless: []FileUsage{}}
	var match []*excluder
	var saves *keepSet
	var except, rest []string // exceptions, and what is out whatever group it is in
	inGroup := map[string][]string{}
	for _, p := range o.Excludes {
		p = strings.TrimSpace(p)
		id, isGroup := strings.CutPrefix(p, GroupPrefix)
		id, _, bound := strings.Cut(id, ":")
		switch {
		case strings.HasPrefix(p, "!"):
			except, rest = append(except, p), append(rest, p)
		case isGroup && slices.Contains(o.Excludes, GroupPrefix+id):
			inGroup[id] = append(inGroup[id], p)
		case !isGroup || bound:
			rest = append(rest, p)
		}
	}
	for _, g := range ExcludeGroups() {
		m, err := newExcluder(BackupOptions{NoDefaultExcludes: true, Excludes: slices.Concat([]string{GroupPrefix + g.ID}, inGroup[g.ID], except)})
		if err != nil {
			return nil, err
		}
		m.marks = false
		if g.ID == "games" {
			saves = m.rules[len(m.rules)-1].keep // and exceptions
		}
		match = append(match, m)
		u.Groups = append(u.Groups, GroupUsage{ExcludeGroup: g, LeftOut: inGroup[g.ID] != nil})
	}
	o.Excludes = rest
	ex, err := newExcluder(o)
	if err != nil {
		return nil, err
	}
	ex.markersLater = !testMarkersFirst
	det := newDetector(max(least/10, 1))
	recent := time.Now().Add(-restlessTime)

	var mu sync.Mutex
	cur := ""
	stop := report(o.Progress, func() Progress {
		mu.Lock()
		defer mu.Unlock()
		return Progress{Phase: "scanning", FilesDone: u.Files, BytesDone: u.Bytes, Current: cur, Errors: u.Errors}
	})
	defer stop()

	helpers := make(chan struct{}, 4*runtime.NumCPU())
	var walk func(native, snap string, at place) usageNode
	walk = func(native, snap string, at place) usageNode {
		var n usageNode
		if ctx.Err() != nil {
			return n
		}
		entries, err := o.Tables.readDir(native)
		if ex.markersLater && !at.root && mayBeMarked(entries, err) && ex.marker(native) != "" {
			return n
		}
		names := ex.look(at.up, entries)
		beside := make([]*listing, len(match))
		for i, m := range match[:at.group] {
			var up *listing
			if at.own != nil {
				up = at.own[i]
			}
			beside[i] = m.look(up, entries)
		}
		if at.group == len(match) && at.kept == 0 && at.sift == nil {
			det.look(native, entries)
		}
		base := ""
		if at.group < len(match) && !at.known {
			base = database(entries)
		}
		var own usageNode
		var wg sync.WaitGroup
		var nmu sync.Mutex
		add := func(c usageNode) {
			nmu.Lock()
			defer nmu.Unlock()
			n.files, n.bytes = n.files+c.files, n.bytes+c.bytes
			n.restFiles, n.restBytes = n.restFiles+c.restFiles, n.restBytes+c.restBytes
		}
		for _, e := range entries {
			cn, cs, dir := filepath.Join(native, e.name), snap+"/"+e.name, e.typ == TypeDir
			if e.err != nil {
				continue
			}
			why, sift := ex.decide(at.sift, names, cn, cs, e.name, dir)
			if why != "" {
				continue
			}
			to := at
			to.root = false
			to.scope, to.own = scope{sift, names}, beside
			to.known = at.known || base != ""
			if at.group < len(match) && at.gsift != nil {
				switch why, search := match[at.group].enter(at.gsift, nil, cn, cs, e.name, dir); {
				case why != "":
					to.gsift = nil // all of it belongs to the group
				case search == nil:
					to = place{scope: to.scope, own: beside, group: len(match), kept: at.group + 1}
				}
			}
			// A game among the installed programs is still a game.
			for i, m := range match[:to.group] {
				if why, search := m.enter(nil, beside[i], cn, cs, e.name, dir); why != "" || search != nil {
					to.group, to.gsift, to.out = i, search, to.out || u.Groups[i].LeftOut
					break
				}
			}
			newSave := to.group == len(match) && !at.saved && saves != nil && saves.match(cs, e.name, dir)
			to.saved = at.saved || newSave
			switch {
			case dir:
				visit := func() {
					c := walk(cn, cs, to)
					if newSave && c.files > 0 {
						det.save(cn, c.files, c.bytes)
					}
					add(c)
				}
				select {
				case helpers <- struct{}{}:
					wg.Add(1)
					go func() {
						defer func() { <-helpers; wg.Done() }()
						visit()
					}()
				default:
					visit()
				}
			case e.typ == TypeFile && sift == nil && (!e.cloud || o.IncludeCloudFiles):
				if to.group < len(match) || to.kept > 0 {
					mu.Lock()
					if to.kept > 0 {
						g := &u.Groups[to.kept-1]
						g.Kept++
						g.KeptBytes += e.size
					} else {
						g := &u.Groups[to.group]
						g.Files++
						g.Bytes += e.size
						if why := matters(cs, entries, e); why != "" && !to.known {
							g.Personal++
							g.PersonalFiles = foremost(g.PersonalFiles, FileUsage{cn, e.size, e.mtime, why})
						}
					}
					mu.Unlock()
				}
				if to.out && to.group < len(match) {
					continue
				}
				if newSave {
					det.save(cn, 1, e.size)
				}
				if to.group == len(match) && to.kept == 0 && at.sift == nil {
					det.file(cn, e)
				}
				own.files++
				own.bytes += e.size
				if e.size >= least/2 && e.mtime.After(recent) && e.mtime.Sub(e.btime) > 24*time.Hour {
					mu.Lock()
					u.Restless = append(u.Restless, FileUsage{Path: cn, Bytes: e.size, ModTime: e.mtime})
					mu.Unlock()
				}
			}
		}
		add(usageNode{own.files, own.bytes, own.files, own.bytes})
		wg.Wait()
		det.folder(native, n)
		if base != "" {
			f := databaseUsage(ctx, o.Tables, native, entries)
			mu.Lock()
			g := &u.Groups[at.group]
			g.Personal++
			g.PersonalFiles = foremost(g.PersonalFiles, f)
			mu.Unlock()
		}
		mu.Lock()
		defer mu.Unlock()
		cur = native
		u.Files, u.Bytes = u.Files+own.files, u.Bytes+own.bytes
		if err != nil {
			u.Errors++
			if o.OnError != nil {
				o.OnError(native, err)
			}
		}
		if n.restBytes >= least {
			u.Folders = append(u.Folders, FolderUsage{Path: native, Files: n.restFiles, Bytes: n.restBytes})
			n.restFiles, n.restBytes = 0, 0
		}
		return n
	}
	for _, s := range sources {
		snap, err := SnapshotPath(s)
		if err != nil {
			return nil, err
		}
		walk(s, snap, place{group: len(match), root: true})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(u.Folders, func(a, b FolderUsage) int { return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Path, b.Path)) })
	slices.SortFunc(u.Restless, func(a, b FileUsage) int { return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Path, b.Path)) })
	u.Suggestions = det.suggestions(sources)
	for i := range u.Suggestions {
		s := &u.Suggestions[i]
		var keep *keepSet
		if s.Group == "games" {
			keep = saves
		}
		s.Personal, s.PersonalFiles = workIn(ctx, o.Tables, s.Path, keep)
	}
	return u, ctx.Err()
}

// foremost adds f to a short list that has databases and disks first, then what
// changed last.
func foremost(list []FileUsage, f FileUsage) []FileUsage {
	order := []string{WhyDatabase, WhyDisk, WhyWork, WhyChanged}
	i, _ := slices.BinarySearchFunc(list, f, func(a, b FileUsage) int {
		return cmp.Or(cmp.Compare(slices.Index(order, a.Why), slices.Index(order, b.Why)), b.ModTime.Compare(a.ModTime))
	})
	list = slices.Insert(list, i, f)
	return list[:min(len(list), shownPersonal)]
}

// matters says why a file that belongs to a group may be the user's own, or
// nothing. snap has forward slashes. entries are what is in its folder.
func matters(snap string, entries []*fsEntry, e *fsEntry) string {
	switch extOf(e.name) {
	case "mdf":
		if e.size >= 1<<20 {
			return WhyDatabase // of SQL Server
		}
	case "vhdx", "vhd", "avhdx", "vmdk", "vdi", "qcow2":
		if e.size >= 10<<20 && time.Since(e.mtime) < usedDiskTime {
			return WhyDisk
		}
	}
	if e.size > 0 && isWork(e.name) && !vendored(snap) && !cameAlong(entries, e) {
		return WhyWork
	}
	return ""
}

// cameAlong reports whether a file was made at the same time as several others
// next to it. An installer does that, a person hardly ever.
func cameAlong(entries []*fsEntry, e *fsEntry) bool {
	if photoExts[extOf(e.name)] {
		return false // cameras are fast
	}
	n := 0
	for _, o := range entries {
		if d := o.mtime.Sub(e.mtime); o != e && o.err == nil && o.typ == TypeFile && d > -10*time.Second && d < 10*time.Second {
			n++
		}
	}
	return n >= 3
}

// database recognises the folder of a database server by what is in it.
func database(entries []*fsEntry) string {
	has := map[string]bool{}
	for _, e := range entries {
		switch e.name {
		case "PG_VERSION", "global", "ibdata1", "WiredTiger.wt":
			has[e.name] = true
		}
	}
	switch {
	case has["PG_VERSION"] && has["global"]:
		return "PostgreSQL"
	case has["ibdata1"]:
		return "MySQL"
	case has["WiredTiger.wt"]:
		return "MongoDB"
	}
	return ""
}

// databaseUsage adds up a folder, because what is left out is not added up otherwise.
func databaseUsage(ctx context.Context, tables *FileTables, dir string, entries []*fsEntry) FileUsage {
	f := FileUsage{Path: dir, Why: WhyDatabase}
	var walk func(dir string, entries []*fsEntry)
	walk = func(dir string, entries []*fsEntry) {
		for _, e := range entries {
			switch {
			case ctx.Err() != nil || e.err != nil:
			case e.typ == TypeDir:
				in, _ := tables.readDir(filepath.Join(dir, e.name))
				walk(filepath.Join(dir, e.name), in)
			case e.typ == TypeFile:
				f.Bytes += e.size
				if e.mtime.After(f.ModTime) {
					f.ModTime = e.mtime
				}
			}
		}
	}
	walk(dir, entries)
	return f
}

// workIn finds what may be the user's own in the folder of a program, or in
// anything else that is suggested. What keep matches is backed up anyway.
func workIn(ctx context.Context, tables *FileTables, dir string, keep *keepSet) (n int64, files []FileUsage) {
	var installed time.Time // when the program was last changed
	var rest []FileUsage
	var walk func(dir string)
	walk = func(dir string) {
		entries, _ := tables.readDir(dir)
		if database(entries) != "" {
			n++
			files = foremost(files, databaseUsage(ctx, tables, dir, entries))
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.name)
			snap := filepath.ToSlash(p)
			switch {
			case ctx.Err() != nil || e.err != nil || keep != nil && keep.match(snap, e.name, e.typ == TypeDir):
			case e.typ == TypeDir:
				walk(p)
			case e.typ == TypeFile:
				if programExts[extOf(e.name)] && e.mtime.After(installed) {
					installed = e.mtime
				}
				if why := matters(snap, entries, e); why != "" {
					n++
					files = foremost(files, FileUsage{p, e.size, e.mtime, why})
				} else if !passingExts[extOf(e.name)] && !strings.Contains(strings.ToLower(snap), "cache") {
					rest = append(rest, FileUsage{p, e.size, e.mtime, WhyChanged})
				}
			}
		}
	}
	walk(dir)
	for _, f := range rest {
		if !installed.IsZero() && f.ModTime.Sub(installed) > 24*time.Hour {
			n++
			files = foremost(files, f)
		}
	}
	return n, files
}
