package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"stowaway/internal/app"
	"stowaway/internal/pricing"
)

var notInName = regexp.MustCompile(`[^A-Za-z0-9 ._-]+`)

// copyName names a copy after its folder, avoiding the names in taken.
func copyName(path string, taken []string) string {
	base := filepath.Base(path)
	if base == string(filepath.Separator) || base == "." {
		base = "drive-" + strings.TrimSuffix(filepath.VolumeName(path), ":")
	}
	base = strings.TrimLeft(notInName.ReplaceAllString(base, "-"), " ._-")
	base = strings.TrimSpace(base[:min(len(base), 60)])
	if base == "" {
		base = "copy"
	}
	return freeName(base, taken)
}

func freeName(base string, taken []string) string {
	name := base
	for i := 2; slices.Contains(taken, name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// localCopy is a copy in a folder; path is absolute.
func localCopy(name, path string) app.DestinationInput {
	return app.DestinationInput{Destination: app.Destination{Name: name, Type: "local", Params: map[string]string{"path": path}}}
}

func placeNames(cfg app.Config) []string {
	var names []string
	for _, d := range slices.Concat(cfg.Destinations, cfg.Copies) {
		names = append(names, d.Name)
	}
	return names
}

func (c *cli) copy(f *flags, args []string) error {
	var d destFlags
	d.register(f)
	verify := f.Bool("verify", false, "with sync, also read everything there and replace what is damaged")
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	action := "list"
	if len(pos) > 0 {
		action, pos = pos[0], pos[1:]
	}
	limits := map[string][2]int{"list": {0, 0}, "add": {0, 1}, "remove": {1, 1}, "sync": {0, 1}, "recover": {1, 1}, "let-go": {1, 1}}
	n, ok := limits[action]
	switch {
	case !ok || len(pos) < n[0] || len(pos) > n[1]:
		return usagef("Use \"copy list\", \"copy add <folder>\", \"copy remove <name>\", \"copy sync [name]\", \"copy recover <name>\" or \"copy let-go <name>\".")
	case *verify && action != "sync":
		return usagef("--verify goes with \"copy sync\".")
	case len(d.specs) > 0 && action != "add":
		return usagef("Flags that describe a place go with \"copy add\".")
	}
	name := ""
	if len(pos) == 1 {
		name = pos[0]
	}
	switch action {
	case "add":
		return c.copyAdd(d.specs, name, *asJSON)
	case "sync":
		return c.jobCommand(*asJSON, func(a *app.App) (*app.Job, error) { return a.StartCopy(name, *verify) })
	case "recover":
		return c.jobCommand(*asJSON, func(a *app.App) (*app.Job, error) { return a.StartAdopt(name) })
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	if action == "list" {
		return c.copyList(a, *asJSON)
	}
	if action == "let-go" {
		if err := a.LetGo(c.ctx, name); err != nil {
			return err
		}
		c.note("Backups that only %q has are deleted there after 30 days.", escape(name))
		return nil
	}
	if err := a.RemoveCopy(name); err != nil {
		return err
	}
	c.note("Stopped keeping the copy %q. Nothing is deleted there.", escape(name))
	return nil
}

func (c *cli) copyAdded(name string) {
	c.note("Added the copy %q. It is filled after the next backup, or now with \"stowaway copy sync\".", escape(name))
}

func (c *cli) copyAdd(specs []*destSpec, folder string, asJSON bool) error {
	described := len(specs) == 1 && (specs[0].plan != "" || specs[0].typ != "")
	switch {
	case len(specs) > 1:
		return usagef("Describe one place; got %d.", len(specs))
	case folder == "" && !described:
		return usagef("Say where the copy goes: a folder, or --plan or --type.")
	case folder != "" && len(specs) == 1 && (described || len(specs[0].params)+len(specs[0].secrets) > 0):
		return usagef("Give either a folder or --plan and --type, not both.")
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	taken := placeNames(a.Config())
	chosen := ""
	if len(specs) == 1 {
		chosen = specs[0].name
	}
	var to app.DestinationInput
	if folder != "" {
		path := c.abs(folder)
		to = localCopy(chosen, path)
		if chosen == "" {
			to.Name = copyName(path, taken)
		}
	} else {
		cat, err := pricing.Load()
		if err != nil {
			return err
		}
		list, err := c.buildDestinations(cat, specs)
		if err != nil {
			return err
		}
		if to = list[0]; chosen == "" {
			to.Name = freeName(to.Name, taken)
		}
		if err := c.confirmHostKeys(a, list[:1]); err != nil {
			return err
		}
		to.Params = list[0].Params
	}
	if err := a.AddCopy(c.ctx, to); err != nil {
		return err
	}
	c.copyAdded(to.Name)
	if asJSON {
		return c.printJSON(to.Destination)
	}
	return nil
}

type copyOutput struct {
	app.CopyStatus
	Path string `json:"path,omitempty"` // of a folder
}

func (c *cli) copyList(a *app.App, asJSON bool) error {
	st, err := a.Status(c.ctx)
	if err != nil {
		return err
	}
	paths := map[string]string{}
	for _, d := range a.Config().Copies {
		if d.Type == "local" {
			paths[d.Name] = d.Params["path"]
		}
	}
	out := []copyOutput{}
	for _, s := range st.Copies {
		out = append(out, copyOutput{s, paths[s.Name]})
	}
	if asJSON {
		return c.printJSON(out)
	}
	if len(out) == 0 {
		c.say("There is no second copy. Add one with \"stowaway copy add <folder on another drive>\".")
		return nil
	}
	var rows [][]string
	for _, o := range out {
		where := o.Path
		if where == "" {
			where = o.Type
		}
		rows = append(rows, []string{o.Name, where, formatTime(o.Synced), copyState(o.CopyStatus)})
	}
	c.table([]column{{title: "NAME"}, {title: "WHERE"}, {title: "UP TO DATE AS OF"}, {title: "STATE", flex: true}}, rows)
	return nil
}

func copyState(s app.CopyStatus) string {
	switch {
	case s.Damaged != "":
		return "problem: damaged: " + s.Damaged
	case s.Away:
		return "away"
	case s.Down != "":
		return "problem: " + s.Down
	case s.Current:
		return "current"
	}
	return "behind"
}

// describeCopies lists the second copies and how far each one is.
func (c *cli) describeCopies(copies []app.CopyStatus) {
	if len(copies) == 0 {
		return
	}
	c.say("Copies:")
	for _, s := range copies {
		text := "not filled yet"
		switch {
		case s.Current:
			text = "up to date"
		case !s.Synced.IsZero():
			text = "up to date as of " + formatTime(s.Synced)
		}
		switch state := copyState(s); state {
		case "current", "behind":
		default:
			text += ", " + state
		}
		c.say("  %-14s %s", escape(s.Name), escape(text))
	}
}
