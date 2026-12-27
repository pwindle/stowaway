package main

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"stowaway/internal/app"
	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

// appendNew adds the entries of more that list does not have yet.
func appendNew(list []string, more ...string) []string {
	list = slices.Clone(list)
	for _, s := range more {
		if !slices.Contains(list, s) {
			list = append(list, s)
		}
	}
	return list
}

func (c *cli) measureUsage(a *app.App, sources, excludes []string, fast bool) (*app.Usage, error) {
	p := c.newProgress()
	defer p.clear()
	return a.Usage(c.ctx, sources, excludes, fast, p.update)
}

const shownFolders = 20

func (c *cli) space(f *flags, args []string) error {
	var excludes, leaveOut list
	f.Var(&excludes, "exclude", "also leave out this `pattern`, only for this measurement (repeatable)")
	f.Var(&leaveOut, "leave-out", "leave the group with this `id` out of backups from now on, or one thing that belongs to it, as in games:C:\\Old\\Game (repeatable)")
	history := f.Bool("history", false, "show what fills the history instead: old versions and deleted files")
	fast := f.Bool("fast", false, "read the file tables of the Windows drives, which takes seconds; Windows asks for permission")
	all := f.Bool("all", false, "list all large folders")
	asJSON := f.json()
	dirs, err := f.parse(args)
	if err != nil {
		return err
	}
	var patterns, ids []string
	for _, g := range repo.ExcludeGroups() {
		ids = append(ids, g.ID)
	}
	for _, id := range leaveOut {
		group, _, _ := strings.Cut(id, ":")
		if !slices.Contains(ids, group) {
			return usagef("There is no group %q. The groups are %s.", group, strings.Join(ids, ", "))
		}
		if err := repo.CheckExclude(repo.GroupPrefix + id); err != nil {
			return usagef("%s.", capitalize(err.Error()))
		}
		patterns = append(patterns, repo.GroupPrefix+id)
	}
	if *history {
		if len(dirs)+len(patterns)+len(excludes) > 0 {
			return usagef("--history shows the whole backup; it takes nothing else.")
		}
		return c.spaceHistory(*all, *asJSON)
	}
	a, err := c.open(len(patterns) > 0)
	if err != nil {
		return err
	}
	defer a.Close()
	cfg := a.Config()
	if len(patterns) > 0 {
		cfg.Excludes = appendNew(cfg.Excludes, patterns...)
		if err := a.UpdateConfig(cfg); err != nil {
			return err
		}
		c.note("Saved. Backups leave out: %s.", strings.Join(leaveOut, ", "))
	}
	sources := cfg.Sources
	switch {
	case len(dirs) > 0:
		if sources, err = c.sources(dirs); err != nil {
			return err
		}
	case len(sources) == 0:
		sources = a.SuggestedSources()
	}
	u, err := c.measureUsage(a, sources, append(cfg.Excludes, excludes...), *fast)
	if err != nil {
		return err
	}
	switch {
	case u.FastError != "":
		c.note("Measured the slow way: %s.", escape(u.FastError))
	case !u.Fast && a.CanScanFast(sources):
		c.note("Faster next time: stowaway space --fast")
	}
	if *asJSON {
		return c.printJSON(u)
	}
	c.describeUsage(u, *all, a.Configured())
	return nil
}

// usdMonth is empty for less than a cent.
func usdMonth(usd float64) string {
	if usd < 0.005 {
		return ""
	}
	return fmt.Sprintf("$%.2f", usd)
}

func whyText(f repo.FileUsage) string {
	switch f.Why {
	case repo.WhyDatabase:
		return "a database"
	case repo.WhyDisk:
		return "a virtual disk in use"
	case repo.WhyChanged:
		return "changed after the installation"
	}
	return "looks like your own work"
}

// describePersonal warns of what would be lost.
func (c *cli) describePersonal(n int64, files []repo.FileUsage) {
	if n == 0 {
		return
	}
	for _, f := range files[:min(len(files), 4)] {
		c.say("    %s, %s, %s: %s", formatSize(f.Bytes), whyText(f), f.ModTime.Local().Format("2006-01-02"), escape(f.Path))
	}
	if n > 4 {
		c.say("    and %d more", n-4)
	}
	if slices.ContainsFunc(files, func(f repo.FileUsage) bool { return f.Why == repo.WhyDatabase }) {
		c.say("    Export a database with its own tool as well (pg_dump, mysqldump): files copied while it runs may not open again.")
	}
}

func (c *cli) describeUsage(u *app.Usage, all, configured bool) {
	c.say("Would be backed up: %s in %d files.", formatSize(u.Bytes), u.Files)
	if usd := usdMonth(u.MonthlyUSD); usd != "" {
		c.say("That costs about %s a month, without history.", usd)
	}
	if u.Errors > 0 {
		c.say("%d folders could not be read.", u.Errors)
	}
	groups := slices.Clone(u.Groups)
	slices.SortStableFunc(groups, func(a, b repo.GroupUsage) int { return cmp.Compare(b.Bytes, a.Bytes) })
	var rows [][]string
	for _, g := range groups {
		if g.Files == 0 {
			continue
		}
		out := "no"
		if g.LeftOut {
			out = "yes"
		}
		rows = append(rows, []string{formatSize(g.Bytes), fmt.Sprint(g.Files), usdMonth(u.SavingUSD[g.ID]), out, g.ID, g.Name})
	}
	if len(rows) > 0 {
		c.say("\nThings you may not want to pay for:")
		c.table([]column{{title: "SIZE", right: true}, {title: "FILES", right: true}, {title: "A MONTH", right: true}, {title: "LEFT OUT"}, {title: "ID"}, {title: "GROUP", flex: true}}, rows)
		if configured {
			c.say("To leave one out: stowaway space --leave-out ID")
		} else {
			c.say("To leave one out: stowaway setup --exclude group:ID")
		}
	}
	for _, g := range groups {
		if g.Kept > 0 && g.ID != "caches" {
			c.say("\n%s: %s in it (%s) stay in the backup, such as saved games.", g.ID, plural(g.Kept, "file", "files"), formatSize(g.KeptBytes))
		}
		if g.Personal > 0 {
			state := "would be"
			if g.LeftOut {
				state = "is"
			}
			c.say("\n%s: look at this before you decide, it %s left out too:", g.ID, state)
			c.describePersonal(g.Personal, g.PersonalFiles)
		}
	}
	c.describeSuggestions(u, all, configured)
	if list := u.Restless; len(list) > 0 {
		if !all {
			list = list[:min(len(list), 5)]
		}
		c.say("\nChanged this week, so the history can grow by up to their size with every backup:")
		for _, f := range list {
			c.say("  %s: %s", formatSize(f.Bytes), escape(f.Path))
		}
	}
	folders := u.Folders
	if !all {
		folders = folders[:min(len(folders), shownFolders)]
	}
	if len(folders) == 0 {
		return
	}
	c.say("\nLargest folders:")
	rows = nil
	for _, d := range folders {
		rows = append(rows, []string{formatSize(d.Bytes), fmt.Sprint(d.Files), d.Path})
	}
	c.table([]column{{title: "SIZE", right: true}, {title: "FILES", right: true}, {title: "FOLDER"}}, rows)
}

func (c *cli) describeSuggestions(u *app.Usage, all, configured bool) {
	list := u.Suggestions
	if !all {
		list = list[:min(len(list), 8)]
	}
	if len(list) == 0 {
		return
	}
	c.say("\nFound in unusual places:")
	for _, s := range list {
		saves := ""
		if usd := usdMonth(u.SavingUSD[s.Pattern]); usd != "" {
			saves = ", " + usd + " a month"
		}
		c.say("  %s%s: %s", formatSize(s.Bytes), saves, escape(s.Path))
		c.say("    seems to belong to %s: %s", s.Group, escape(s.Why))
		if s.Kept > 0 {
			c.say("    %s would stay in the backup, such as saved games", plural(s.Kept, "file", "files"))
		}
		if s.Personal > 0 {
			c.say("    Look at this first, it would be left out too:")
			c.describePersonal(s.Personal, s.PersonalFiles)
		}
	}
	if n := len(u.Suggestions) - len(list); n > 0 {
		c.say("  and %d more, see --all", n)
	}
	p := strings.TrimRight(strings.TrimPrefix(list[0].Pattern, repo.GroupPrefix), `/\`)
	if configured {
		c.say("To leave one out: stowaway space --leave-out %s", quoteArg(p))
	} else {
		c.say("To leave one out: stowaway setup --exclude %s", quoteArg(repo.GroupPrefix+p))
	}
}

func quoteArg(s string) string { return `"` + escape(s) + `"` }

func (c *cli) spaceHistory(all, asJSON bool) error {
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	u, err := a.HistoryUsage(c.ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return c.printJSON(u)
	}
	if u.Snapshots == 0 {
		c.say("No backups yet. Run \"stowaway backup\".")
		return nil
	}
	c.say("The newest backup takes %s. Old versions and deleted files of %s take %s more, back to %s.",
		formatSize(u.Bytes), plural(int64(u.Snapshots), "backup", "backups"), formatSize(u.OldBytes), u.Oldest.Local().Format("2006-01-02"))
	items := u.Items
	if !all {
		items = items[:min(len(items), shownFolders)]
	}
	if len(items) == 0 {
		return nil
	}
	c.say("\nWhat fills the history of this computer:")
	var rows [][]string
	for _, it := range items {
		note := ""
		if it.Gone {
			note = "deleted"
		}
		rows = append(rows, []string{formatSize(it.Bytes), fmt.Sprint(it.Versions), note, it.Path})
	}
	c.table([]column{{title: "SIZE", right: true}, {title: "OLD VERSIONS", right: true}, {}, {title: "FILE OR FOLDER"}}, rows)
	c.say("To take one out of the old backups: stowaway trim PATH")
	return nil
}

// trim takes things out of old backups.
func (c *cli) trim(f *flags, args []string) error {
	dry := f.Bool("dry-run", false, "only show what would be freed")
	yes := f.Bool("yes", false, "do not ask for confirmation")
	asJSON := f.json()
	patterns, err := f.parse(args)
	if err != nil {
		return err
	}
	if !*dry && !*yes && !c.inTTY {
		return usagef("Add --yes to change the old backups, or --dry-run to see what would happen.")
	}
	for _, p := range patterns {
		if err := repo.CheckExclude(p); err != nil {
			return usagef("%s.", capitalize(err.Error()))
		}
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	if len(patterns) == 0 {
		if patterns = app.OwnPatterns(a.Config().Excludes); len(patterns) == 0 {
			return usagef("Your settings leave nothing out. Name what to take out of the old backups.")
		}
	}
	if *dry || !*yes {
		c.note("Looking through the old backups.")
		p, err := a.PreviewStrip(c.ctx, patterns)
		if err != nil {
			return err
		}
		if *dry && *asJSON {
			return c.printJSON(p)
		}
		if p.Snapshots == 0 {
			c.say("The old backups hold nothing of it.")
			return nil
		}
		saves := ""
		if usd := usdMonth(p.SavingUSD); usd != "" {
			saves = ", about " + usd + " a month"
		}
		c.say("%s hold something of it, up to %s. Without it, %s get free%s.", capitalize(plural(int64(p.Snapshots), "backup", "backups")),
			plural(p.Files, "file", "files"), formatSize(p.Bytes), saves)
		if *dry {
			return nil
		}
		ok, err := c.confirm(fmt.Sprintf("Take it out of the old backups? For %s you can undo this with \"stowaway undelete\".", plural(int64(p.UndoDays), "day", "days")))
		if err != nil {
			return err
		}
		if !ok {
			return exitStatus{exitError, "Nothing was changed."}
		}
	}
	j, err := c.runJob(a, func() (*app.Job, error) { return a.StartStrip(patterns) })
	if err != nil {
		return err
	}
	return c.report(j, *asJSON)
}

type importOutput struct {
	App string `json:"app"`
	backupapp.Settings
	History *backupapp.History  `json:"history,omitempty"`
	Choices []app.HistoryChoice `json:"history_choices,omitempty"` // in the order of history.old_versions
	Applied bool                `json:"applied"`
}

// backblaze is what the command was called when it knew only that program.
func (c *cli) backblaze(f *flags, args []string) error {
	return c.takeOver(f, args, app.Backblaze)
}

func (c *cli) importFrom(f *flags, args []string) error { return c.takeOver(f, args, "") }

func (c *cli) takeOver(f *flags, args []string, id string) error {
	history := f.Bool("history", false, "measure with the records of that program how much old versions would take")
	apply := f.Bool("apply", false, "back up the same folders and leave out the same things")
	yes := f.Bool("yes", false, "do not ask for confirmation")
	asJSON := f.json()
	rest, err := f.parse(args)
	if err != nil {
		return err
	}
	if id == "" && len(rest) == 1 {
		id, rest = rest[0], nil
	}
	if len(rest) > 0 {
		return usagef("Name one program: backblaze, file-history or duplicati.")
	}
	if *apply && !*yes && !c.inTTY {
		return usagef("Add --yes to take over these settings.")
	}
	a, err := c.open(*apply)
	if err != nil {
		return err
	}
	defer a.Close()
	if id == "" {
		apps := a.BackupApps()
		if len(apps) == 0 {
			return exitStatus{exitError, "No backup program that Stowaway can read was found on this computer. It knows Backblaze, File History and Duplicati."}
		}
		if len(apps) > 1 {
			var ids []string
			for _, o := range apps {
				ids = append(ids, o.ID)
			}
			return usagef("There are several backup programs here. Name one: %s.", strings.Join(ids, ", "))
		}
		id = apps[0].ID
	}
	name := appName(id)
	s, err := a.BackupAppSettings(id)
	if errors.Is(err, repo.ErrNotFound) {
		return usagef("Name one program: backblaze, file-history or duplicati.")
	}
	if errors.Is(err, backupapp.ErrNotFound) {
		return exitStatus{exitError, capitalize(err.Error()) + "."}
	}
	if err != nil {
		return err
	}
	cfg := a.Config()
	excludes := appendNew(cfg.Excludes, s.Excludes...)
	out := importOutput{App: id, Settings: *s}
	if !*asJSON {
		c.describeSettings(name, s)
	}
	if *history {
		c.note("Reading the records of %s. This can take a few minutes.", name)
		h, err := a.BackupAppHistory(c.ctx, id, s.Sources, excludes)
		if errors.Is(err, backupapp.ErrNotFound) {
			return exitStatus{exitError, name + " has no upload logs on this computer, so there is nothing to measure."}
		}
		if err != nil {
			return err
		}
		out.History, out.Choices = h, app.HistoryChoices()
		if !*asJSON {
			c.describeHistory(h)
		}
	}
	if *apply {
		if !*yes {
			ok, err := c.confirm(fmt.Sprintf("This replaces the folders to back up with %s and leaves out what %s leaves out. Continue?",
				escape(strings.Join(s.Sources, ", ")), name))
			if err != nil {
				return err
			}
			if !ok {
				return exitStatus{exitError, "Nothing was changed."}
			}
		}
		cfg.Sources, cfg.Excludes = s.Sources, excludes
		if err := a.UpdateConfig(cfg); err != nil {
			return err
		}
		out.Applied = true
		c.note("Saved.")
	}
	if *asJSON {
		return c.printJSON(out)
	}
	return nil
}

func appName(id string) string {
	switch id {
	case app.FileHistory:
		return "File History"
	case app.Duplicati:
		return "Duplicati"
	}
	return "Backblaze"
}

func (c *cli) describeSettings(name string, s *backupapp.Settings) {
	c.say("%s backs up: %s", name, escape(strings.Join(s.Sources, ", ")))
	c.say("Exclusion rules: %d", len(s.Excludes))
	if s.Bytes > 0 {
		c.say("%s says it protects %s in %d files.", name, formatSize(s.Bytes), s.Files)
	}
	for _, n := range s.Notes {
		c.say("Note: %s", escape(n))
	}
}

func (c *cli) describeHistory(h *backupapp.History) {
	c.say("\nCurrent size:                  %s", formatSize(h.Bytes))
	c.say("Uploaded in the last 30 days:  %s", formatSize(h.MonthBytes))
	if !h.Since.IsZero() {
		c.say("The records start on %s.", h.Since.Local().Format("2006-01-02"))
	}
	c.say("\nWhat old versions would take besides the current files:")
	choices := app.HistoryChoices()
	var rows [][]string
	for i, ch := range choices[:min(len(choices), len(h.OldVersions))] {
		rows = append(rows, []string{ch.ID, "at most " + formatSize(h.OldVersions[i]), ch.Name})
	}
	c.table([]column{{title: "HISTORY"}, {title: "EXTRA", right: true}, {title: "KEEPS", flex: true}}, rows)
	c.say("These are upper limits, because Stowaway stores only the changed parts of files.")
	if len(h.Folders) == 0 || h.FoldersFor < 0 || h.FoldersFor >= len(choices) {
		return
	}
	c.say("\nMost old versions come from (history %s):", choices[h.FoldersFor].ID)
	rows = nil
	for _, d := range h.Folders {
		rows = append(rows, []string{formatSize(d.Bytes), d.Path})
	}
	c.table([]column{{title: "SIZE", right: true}, {title: "FOLDER"}}, rows)
}
