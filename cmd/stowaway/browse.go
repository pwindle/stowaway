package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"

	"stowaway/internal/app"
	"stowaway/internal/repo"
)

func (c *cli) snapshotPath(arg string) (string, error) {
	return snapshotPath(arg, c.cwd, runtime.GOOS == "windows")
}

// abs makes a native path absolute against the current directory.
func (c *cli) abs(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if v := filepath.VolumeName(p); v != "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
	}
	return filepath.Join(c.cwd, p)
}

// isSnapshotID reports whether s can name a backup rather than a path.
func isSnapshotID(s string) bool {
	if s == "latest" {
		return true
	}
	if len(s) < 4 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

func resolve(c *cli, r *repo.Repo, id string) (string, error) {
	s, err := r.Snapshot(c.ctx, id)
	if errors.Is(err, repo.ErrNotFound) {
		return "", fmt.Errorf("there is no backup %q; \"stowaway snapshots\" lists them", id)
	}
	if err != nil {
		return "", err
	}
	return s.ID, nil
}

func notFound(err error, path string) error {
	if errors.Is(err, repo.ErrNotFound) {
		return fmt.Errorf("%s is not in that backup; \"stowaway find\" searches by name", path)
	}
	return err
}

func (c *cli) snapshots(f *flags, args []string) error {
	deleted := f.Bool("deleted", false, "list deleted backups that \"stowaway undelete\" can still bring back")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	if *deleted {
		return c.deletedSnapshots(a, *asJSON)
	}
	list, err := r.Snapshots(c.ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(orEmpty(list))
	}
	if len(list) == 0 {
		c.say("No backups yet. Run \"stowaway backup\".")
		return nil
	}
	var rows [][]string
	for _, s := range list {
		note := ""
		if s.Pinned {
			note = "kept for good"
		}
		rows = append(rows, []string{shortID(s.ID), formatTime(s.Time), s.Host, fmt.Sprint(s.Stats.Files),
			formatSize(s.Stats.Bytes), formatSize(s.Stats.BytesUploaded), fmt.Sprint(s.Stats.Errors), note})
	}
	c.table([]column{{title: "ID"}, {title: "TIME"}, {title: "COMPUTER"}, {title: "FILES", right: true},
		{title: "SIZE", right: true}, {title: "UPLOADED", right: true}, {title: "ERRORS", right: true}, {}}, rows)
	return nil
}

func (c *cli) deletedSnapshots(a *app.App, asJSON bool) error {
	list, err := a.RemovedSnapshots(c.ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return c.printJSON(orEmpty(list))
	}
	if len(list) == 0 {
		c.say("No deleted backup can be brought back.")
		return nil
	}
	var rows [][]string
	for _, d := range list {
		rows = append(rows, []string{shortID(d.Snapshot.ID), formatTime(d.Snapshot.Time), d.Snapshot.Host, formatTime(d.RemovedAt), d.RemovedBy, formatTime(d.Until)})
	}
	c.table([]column{{title: "ID"}, {title: "TIME"}, {title: "COMPUTER"}, {title: "DELETED"}, {title: "BY"}, {title: "GONE AFTER"}}, rows)
	return nil
}

func (c *cli) undelete(f *flags, args []string) error {
	all := f.Bool("all", false, "bring back every deleted backup")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if *all == (len(pos) > 0) {
		return usagef("Name the backups to bring back, or use --all. \"stowaway snapshots --deleted\" lists them.")
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	list, err := a.RemovedSnapshots(c.ctx)
	if err != nil {
		return err
	}
	var ids []string
	for _, d := range list {
		if *all {
			ids = append(ids, d.Snapshot.ID)
		}
	}
	for _, p := range pos {
		n := len(ids)
		for _, d := range list {
			if strings.HasPrefix(d.Snapshot.ID, p) {
				ids = append(ids, d.Snapshot.ID)
			}
		}
		switch len(ids) - n {
		case 1:
		case 0:
			return fmt.Errorf("no deleted backup %q can be brought back; \"stowaway snapshots --deleted\" lists them", p)
		default:
			return fmt.Errorf("%q stands for more than one deleted backup; type more of it", p)
		}
	}
	if len(ids) == 0 {
		c.say("No deleted backup can be brought back.")
		return nil
	}
	if err := a.RestoreRemoved(c.ctx, ids); err != nil {
		return err
	}
	noun := "backups. They are"
	if len(ids) == 1 {
		noun = "backup. It is"
	}
	c.say("Brought back %d %s kept for good, until \"stowaway keep --off\".", len(ids), noun)
	return nil
}

func (c *cli) keep(f *flags, args []string) error {
	off := f.Bool("off", false, "let the history setting decide again")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("Name one backup. \"stowaway snapshots\" lists them.")
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	s, err := r.Snapshot(c.ctx, pos[0])
	if err != nil {
		return fmt.Errorf("there is no backup %q; \"stowaway snapshots\" lists them", pos[0])
	}
	if err := a.Pin(c.ctx, s.ID, !*off); err != nil {
		return err
	}
	if *off {
		c.say("The history setting decides again about the backup of %s.", formatTime(s.Time))
	} else {
		c.say("The backup of %s is kept for good.", formatTime(s.Time))
	}
	return nil
}

func (c *cli) ls(f *flags, args []string) error {
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	id, path := "latest", "/"
	switch {
	case len(pos) > 2:
		return usagef("ls takes at most a snapshot and a path.")
	case len(pos) == 2:
		id, path = pos[0], pos[1]
	case len(pos) == 1 && isSnapshotID(pos[0]):
		id = pos[0]
	case len(pos) == 1:
		path = pos[0]
	}
	if path, err = c.snapshotPath(path); err != nil {
		return usageError{capitalize(err.Error()) + "."}
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	if id, err = resolve(c, r, id); err != nil {
		return err
	}
	list, err := r.List(c.ctx, id, path)
	if err != nil {
		return notFound(err, path)
	}
	if *asJSON {
		return c.printJSON(orEmpty(list))
	}
	var rows [][]string
	for _, e := range list {
		name, size := e.Name, formatSize(e.Size)
		switch e.Type {
		case repo.TypeDir:
			name, size = name+"/", ""
		case repo.TypeSymlink:
			name, size = name+" -> "+e.LinkTarget, ""
		}
		rows = append(rows, []string{size, formatTime(e.ModTime), name})
	}
	// Names are never shortened: they are what the user came for.
	writeTable(c.out, []column{{title: "SIZE", right: true}, {title: "MODIFIED"}, {title: "NAME"}}, rows, 0)
	return nil
}

func (c *cli) find(f *flags, args []string) error {
	id := f.String("snapshot", "latest", "the backup `id` to search")
	limit := f.Int("limit", 200, "show at most this many matches")
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("find needs one pattern.")
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	full, err := resolve(c, r, *id)
	if err != nil {
		return err
	}
	list, err := r.Search(c.ctx, full, pos[0], *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(orEmpty(list))
	}
	if len(list) == 0 {
		c.note("Nothing matches.")
		return nil
	}
	for _, e := range list {
		c.say("%s", escape(e.Path))
	}
	if *limit > 0 && len(list) >= *limit {
		c.note("Stopped after %d matches; use --limit for more.", *limit)
	}
	return nil
}

// onePath parses a command that takes exactly one path.
func (c *cli) onePath(f *flags, args []string) (string, error) {
	pos, err := f.parse(args)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		return "", usagef("%s needs one path.", f.cmd.name)
	}
	p, err := c.snapshotPath(pos[0])
	if err != nil {
		return "", usageError{capitalize(err.Error()) + "."}
	}
	return p, nil
}

func (c *cli) versions(f *flags, args []string) error {
	asJSON := f.json()
	path, err := c.onePath(f, args)
	if err != nil {
		return err
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	list, err := r.Versions(c.ctx, path)
	if err != nil {
		return notFound(err, path)
	}
	if *asJSON {
		return c.printJSON(orEmpty(list))
	}
	if len(list) == 0 {
		return fmt.Errorf("no backup holds %s", path)
	}
	var rows [][]string
	for _, v := range list {
		rows = append(rows, []string{shortID(v.SnapshotID), formatTime(v.Time), formatTime(v.LastSeen), formatTime(v.Entry.ModTime), formatSize(v.Entry.Size)})
	}
	c.table([]column{{title: "ID"}, {title: "FIRST BACKED UP"}, {title: "LAST SEEN"}, {title: "MODIFIED"}, {title: "SIZE", right: true}}, rows)
	c.say("Get one back with \"stowaway restore --snapshot <ID> <path>\".")
	return nil
}

func (c *cli) cat(f *flags, args []string) error {
	id := f.String("snapshot", "latest", "the backup `id` to read from")
	path, err := c.onePath(f, args)
	if err != nil {
		return err
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	full, err := resolve(c, r, *id)
	if err != nil {
		return err
	}
	rc, e, err := r.OpenFile(c.ctx, full, path)
	if err != nil {
		return notFound(err, path)
	}
	defer rc.Close()
	if e.Type != repo.TypeFile {
		return fmt.Errorf("%s is not a file", path)
	}
	_, err = io.Copy(c.out, rc)
	return err
}

func (c *cli) diff(f *flags, args []string) error {
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usagef("diff needs two backup IDs, the older one first.")
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	for i := range pos {
		if pos[i], err = resolve(c, r, pos[i]); err != nil {
			return err
		}
	}
	list, err := r.Diff(c.ctx, pos[0], pos[1])
	if err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(orEmpty(list))
	}
	if len(list) == 0 {
		c.say("No differences.")
		return nil
	}
	var rows [][]string
	for _, d := range list {
		rows = append(rows, []string{d.Change, formatSize(d.Size), d.Path})
	}
	writeTable(c.out, []column{{title: "CHANGE"}, {title: "SIZE", right: true}, {title: "PATH"}}, rows, 0)
	return nil
}
