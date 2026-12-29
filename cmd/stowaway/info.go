package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/pricing"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

func (c *cli) status(f *flags, args []string) error {
	dismiss := f.Bool("dismiss-alarm", false, "confirm that a large change was intended or that you know of missing backups, so that old ones are cleaned up again")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	defer a.Close()
	if *dismiss {
		if !a.Configured() {
			return app.ErrNotConfigured
		}
		if err := a.DismissAlarm(); err != nil {
			return err
		}
		if err := a.DismissVanished(); err != nil {
			return err
		}
		c.note("The alarm is dismissed. Old backups are cleaned up again.")
	}
	// A running service knows about its own jobs, so ask it first.
	svc := findService(c.ctx, a.Home())
	var st *app.Status
	if svc != nil {
		st, _ = svc.status(c.ctx)
	}
	if st == nil {
		if st, err = a.Status(c.ctx); err != nil {
			return err
		}
	}
	if *asJSON {
		st.Problems, st.Destinations, st.Members = orEmpty(st.Problems), orEmpty(st.Destinations), orEmpty(st.Members)
		st.Copies = orEmpty(st.Copies)
		return c.printJSON(st)
	}
	if !st.Configured {
		c.say("Stowaway is not set up on this computer. Run \"stowaway setup\".")
		return nil
	}
	if st.RestoreOnly {
		c.say("This computer only gets files back. It is not backed up, and changes nothing in the backup.")
	} else if st.Healthy {
		c.say("Backups are healthy.")
	} else {
		c.say("Backups need attention.")
	}
	for _, p := range st.Problems {
		c.say("  - %s", escape(p))
	}
	c.describeAlarm(st.Alarm)
	if st.Alarm == nil && slices.Contains(st.Codes, app.ProblemVanished) {
		c.say("Once you have looked into it, run \"stowaway status --dismiss-alarm\".")
	}
	for _, cp := range st.Copies {
		if cp.OnlyHere > 0 {
			c.say("Bring them back with \"stowaway copy recover %s\", or give them up with \"stowaway copy let-go %s\".", escape(cp.Name), escape(cp.Name))
		}
	}
	c.describeStorage(st)
	if st.RestoreOnly {
		return nil
	}
	c.describeCopies(st.Copies)
	if b := st.LastBackup; b != nil {
		c.say("Last backup:   %s, %d files, %s", formatTime(b.Time), b.Stats.Files, formatSize(b.Stats.Bytes))
	} else {
		c.say("Last backup:   never")
	}
	c.say("Last verified: %s", formatTime(st.LastVerified))
	switch {
	case st.Paused:
		c.say("Next backup:   paused")
	case !st.NextBackup.IsZero():
		c.say("Next backup:   %s", formatTime(st.NextBackup))
	default:
		c.say("Next backup:   not scheduled")
	}
	if s := st.Stats; s != nil {
		noun := "backups"
		if s.Snapshots == 1 {
			noun = "backup"
		}
		c.say("Stored:        %s in %d %s", formatSize(s.StoredBytes+s.TrashBytes), s.Snapshots, noun)
	}
	if j := st.Running; j != nil {
		c.say("Running now:   %s, started %s, %s done", j.Kind, formatTime(j.Started), formatSize(j.Progress.BytesDone))
	}
	if svc != nil {
		c.say("Service:       running (process %d)", svc.PID)
	} else {
		c.say("Service:       not running; scheduled backups need \"stowaway serve --background\"")
	}
	return nil
}

// describeAlarm says how to look into a suspicious change and how to confirm it.
func (c *cli) describeAlarm(al *app.Alarm) {
	if al == nil {
		return
	}
	if al.Before != "" && al.Snapshot != "" {
		c.say("See what changed with \"stowaway diff %s %s\".", escape(shortID(al.Before)), escape(shortID(al.Snapshot)))
	}
	c.say("If the change was intended, run \"stowaway status --dismiss-alarm\".")
}

// describeStorage lists the destinations and how each is doing.
func (c *cli) describeStorage(st *app.Status) {
	if len(st.Members) == 0 {
		c.say("Storage:       %s", escape(strings.Join(st.Destinations, ", ")))
		return
	}
	c.say("Storage:")
	for _, m := range st.Members {
		state := "ok"
		switch {
		case m.Down != "":
			state = "not reachable: " + escape(m.Down)
		case m.Behind:
			state = "behind: will be repaired automatically"
		}
		c.say("  %-14s %s", escape(m.Name), state)
	}
	for _, m := range st.Members {
		if m.Down != "" && st.Redundancy.Parity > 0 {
			c.say("If %s does not come back, rebuild it somewhere else with \"stowaway replace %s\".", escape(m.Name), escape(m.Name))
		}
	}
}

func (c *cli) cost(f *flags, args []string) error {
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	r, err := a.Cost(c.ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(r)
	}
	c.say("Stored: %s", formatGB(r.StoredGB))
	planLine := func(label string, plans []pricing.Ranked, total float64) {
		var names []string
		for _, p := range plans {
			names = append(names, p.Plan.Provider+" "+p.Plan.Name)
		}
		c.say("%-9s%s per month (%s)", label, money(total), escape(strings.Join(names, " + ")))
	}
	if len(r.Current) > 0 {
		planLine("You pay", r.Current, r.CurrentUSD)
	}
	if len(r.Copies) > 0 {
		planLine("Copies", r.Copies, r.CopiesUSD)
	}
	if len(r.UnknownPricing) > 0 {
		c.say("No price is known for: %s", escape(strings.Join(r.UnknownPricing, ", ")))
	}
	if len(r.Best) > 0 {
		planLine("Cheapest", r.Best, r.BestUSD)
	}
	if r.SavingUSD > 0.005 {
		c.say("Switching saves %s per month; moving costs %s once.", money(r.SavingUSD), money(r.MoveCostUSD))
		if r.PaybackMonths > 0 {
			c.say("It pays for itself in %.1f months. To switch: stowaway move --plan %s", r.PaybackMonths, r.Best[0].Plan.ID)
		}
	}
	for _, ref := range r.References {
		c.say("For comparison, %s: %s per month.", ref.Name, money(ref.MonthlyUSD))
	}
	if r.OverBudget {
		c.say("This is above your monthly budget.")
	}
	return nil
}

// parseSplit reads "2+1".
func parseSplit(s string) (data, parity int, err error) {
	if s == "" {
		return 1, 0, nil
	}
	d, p, ok := strings.Cut(s, "+")
	data, e1 := strconv.Atoi(d)
	parity, e2 := strconv.Atoi(p)
	if !ok || e1 != nil || e2 != nil || data < 1 || parity < 0 || data+parity > 16 {
		return 0, 0, usagef("--split is written as data+parity, for example 2+1.")
	}
	return data, parity, nil
}

type providersOutput struct {
	SizeGB      float64             `json:"size_gb"`
	CatalogDate string              `json:"catalog_date"`
	Ranking     []pricing.Ranked    `json:"ranking"` // for one provider's share of the data
	Split       *pricing.Split      `json:"split,omitempty"`
	References  []providerReference `json:"references"`
}

type providerReference struct {
	pricing.Reference
	// BreakevenGB is the size above which the cheapest choice costs more than
	// this flat rate; null if it never does.
	BreakevenGB *float64 `json:"breakeven_gb"`
}

func (c *cli) providers(f *flags, args []string) error {
	size := f.String("size", "1TB", "amount of data to price")
	split := f.String("split", "", "spread over providers as `data+parity`, e.g. 2+1")
	all := f.Bool("all", false, "also list excluded plans and why")
	notes := f.Bool("notes", false, "print the full notes of every plan")
	region := f.String("region", "", "only plans offered in this `region`")
	official := f.Bool("official-only", false, "only prices checked on the provider's own page")
	thaw := f.Bool("include-thaw", false, "also rank archive plans that need a thaw before restoring")
	catalog := f.String("catalog", "", "use this price catalog `file`")
	history := f.String("history", "", "add room for old versions kept as this `choice`: "+historyIDs())
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	bytes, err := parseSize(*size)
	if err != nil {
		return usageError{capitalize(err.Error()) + "."}
	}
	data, parity, err := parseSplit(*split)
	if err != nil {
		return err
	}
	var kept app.HistoryChoice
	if *history != "" {
		if kept, err = historyChoice(*history); err != nil {
			return err
		}
		bytes = withHistory(bytes, kept)
	}
	cat, err := pricing.Load()
	if *catalog != "" {
		cat, err = pricing.LoadFile(*catalog)
	}
	if err != nil {
		return err
	}
	filter := pricing.Filter{IncludeThaw: *thaw, OfficialOnly: *official}
	if *region != "" {
		filter.Regions = []string{*region}
	}
	gb := float64(bytes) / 1e9
	share := gb / float64(data)
	out := providersOutput{SizeGB: gb, CatalogDate: cat.Updated}
	ranking := cat.Rank(pricing.DefaultProfile(share), filter)
	for _, r := range ranking {
		if r.Excluded == "" || *all {
			out.Ranking = append(out.Ranking, r)
		}
	}
	if data+parity > 1 {
		s, err := cat.CheapestSplit(pricing.DefaultProfile(gb), filter, data, parity)
		if err != nil {
			return err
		}
		out.Split = &s
	}
	for _, ref := range cat.References {
		pr := providerReference{Reference: ref}
		if len(ranking) > 0 && ranking[0].Excluded == "" && data+parity == 1 {
			if b := cat.Breakeven(ranking[0].Plan, ref); !math.IsInf(b, 1) {
				pr.BreakevenGB = &b
			}
		}
		out.References = append(out.References, pr)
	}
	out.Ranking = orEmpty(out.Ranking)
	if *asJSON {
		return c.printJSON(out)
	}

	if *history != "" {
		c.say("Includes %d%% more for old versions (history %s): %s in all.", kept.ExtraPercent, kept.ID, formatGB(gb))
	}
	if out.Split == nil {
		c.say("Monthly cost of storing %s (catalog of %s, USD, list prices):\n", formatGB(gb), cat.Updated)
	} else {
		c.say("Each provider holds %s of %s in a %d+%d split (catalog of %s, USD):\n", formatGB(share), formatGB(gb), data, parity, cat.Updated)
	}
	cols := []column{{title: "PLAN"}, {title: "PROVIDER"}, {title: "MONTH", right: true}, {title: "YEAR", right: true},
		{title: "FULL RESTORE", right: true}, {title: "NOTES", flex: true}}
	var rows [][]string
	for _, r := range out.Ranking {
		if r.Excluded != "" && r.Plan.Risk != "" && r.Cost.TotalUSD > 0 {
			rows = append(rows, []string{r.Plan.ID, r.Plan.Provider, money(r.Cost.TotalUSD), money(r.YearlyUSD), money(r.FullRestoreUSD), r.Excluded})
			continue
		}
		if r.Excluded != "" {
			rows = append(rows, []string{r.Plan.ID, r.Plan.Provider, "-", "-", "-", "excluded: " + r.Excluded})
			continue
		}
		note := r.Plan.Notes
		if r.Plan.VATExcluded {
			note = "plus VAT. " + note
		}
		if r.Plan.Confidence != "official" {
			note = "price from a secondary source. " + note
		}
		rows = append(rows, []string{r.Plan.ID, r.Plan.Provider, money(r.Cost.TotalUSD), money(r.YearlyUSD), money(r.FullRestoreUSD), note})
	}
	c.table(cols, rows)
	if *notes {
		c.say("")
		for _, r := range out.Ranking {
			c.say("%s: %s", r.Plan.ID, r.Plan.Notes)
		}
	}
	if s := out.Split; s != nil {
		var names []string
		for _, p := range s.Plans {
			names = append(names, p.Plan.ID)
		}
		c.say("\nCheapest %d+%d split: %s, %s per month, %s per year.", data, parity, strings.Join(names, " + "), money(s.TotalUSD), money(s.TotalUSD*12))
		c.say("Any %d of the %d providers are enough to restore everything.", data, data+parity)
	}
	c.say("")
	for _, ref := range out.References {
		line := fmt.Sprintf("Flat rate for comparison: %s, %s per month.", ref.Name, money(ref.MonthlyUSD))
		if out.Split == nil && len(ranking) > 0 && ranking[0].Excluded == "" {
			switch {
			case ref.BreakevenGB == nil:
				line += fmt.Sprintf(" %s stays cheaper at any size.", ranking[0].Plan.ID)
			case *ref.BreakevenGB == 0:
				line += fmt.Sprintf(" It is cheaper than %s at any size.", ranking[0].Plan.ID)
			default:
				line += fmt.Sprintf(" %s is cheaper below %s.", ranking[0].Plan.ID, formatGB(*ref.BreakevenGB))
			}
		}
		c.say("%s", line)
	}
	c.say("Prices assume 5%% of the data changes each month and one full restore every two years.")
	return nil
}

func (c *cli) backends(f *flags, args []string) error {
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	types := storage.Types()
	if *asJSON {
		return c.printJSON(orEmpty(types))
	}
	for _, t := range types {
		c.say("%s: %s", t.Name, t.Title)
		if t.Help != "" {
			c.say("  %s", t.Help)
		}
		for _, fl := range t.Fields {
			flag := "--param " + fl.Key + "=..."
			if fl.Secret {
				flag = "--secret " + fl.Key + "=env:NAME"
			}
			extra := ""
			if fl.Required {
				extra = " (required)"
			} else if fl.Default != "" {
				extra = " (default " + fl.Default + ")"
			}
			c.say("  %-42s %s%s", flag, fl.Label, extra)
		}
		c.say("")
	}
	return nil
}

func (c *cli) version(f *flags, args []string) error {
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(map[string]string{"version": repo.Version, "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH})
	}
	c.say("stowaway %s (%s, %s/%s)", repo.Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return nil
}

func (c *cli) config(f *flags, args []string) error {
	test := f.Bool("test-notification", false, "send a test message with the current notify settings")
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if *test {
		if len(pos) > 0 {
			return usagef("Use \"config --test-notification\" on its own.")
		}
		return c.testNotification()
	}
	want := map[string]int{"show": 1, "get": 2, "set": 3, "export": 2, "import": 2}
	if len(pos) == 0 || want[pos[0]] != len(pos) {
		return usagef("Use \"config show\", \"config get <key>\", \"config set <key> <value>\", \"config export <file>\" or \"config import <file>\".")
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	cfg := a.Config()
	if pos[0] == "show" {
		return c.printJSON(cfg)
	}
	switch pos[0] {
	case "export":
		return c.exportSettings(a, pos[1])
	case "import":
		return c.importSettings(a, pos[1])
	}
	if pos[0] == "set" && pos[1] == "history" {
		h, err := historyChoice(pos[2])
		if err != nil {
			return err
		}
		cfg.Retention = h.Policy
		if err := a.UpdateConfig(cfg); err != nil {
			return err
		}
		c.note("Saved: %s. %s", h.Name, h.Help)
		return nil
	}
	v, err := configField(&cfg, pos[1])
	if err != nil {
		return err
	}
	if pos[0] == "get" {
		if v.Kind() == reflect.String && !*asJSON {
			c.say("%s", escape(v.String()))
			return nil
		}
		return c.printJSON(v.Interface())
	}
	switch top, _, _ := strings.Cut(pos[1], "."); top {
	case "version", "repo_id", "destinations", "redundancy":
		return usagef("%s cannot be changed with config set; use \"stowaway move\" to change storage.", top)
	}
	if err := setValue(v, pos[2]); err != nil {
		return usagef("Cannot set %s: %v.", pos[1], err)
	}
	if cfg.Schedule.Mode == app.ScheduleDaily && cfg.Schedule.At == "" {
		cfg.Schedule.At = "02:00"
	}
	if err := a.UpdateConfig(cfg); err != nil {
		return err
	}
	c.note("Saved.")
	if *asJSON {
		return c.printJSON(a.Config())
	}
	return nil
}

func (c *cli) exportSettings(a *app.App, path string) error {
	f, err := a.ExportSettings()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // never over something else
	if err != nil {
		return err
	}
	_, err = file.Write(append(b, '\n'))
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	c.note("Saved the settings to %s. Passwords, keys and the passphrase are not in it.", escape(path))
	return nil
}

func (c *cli) importSettings(a *app.App, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	r, err := app.ParseSettings(b)
	if err != nil {
		return err
	}
	if err := a.UpdateConfig(r.Settings); err != nil {
		return err
	}
	for _, m := range r.Missing {
		c.note("This computer has no folder %s.", escape(m))
	}
	c.note("Took over the settings. The storage of this computer is unchanged.")
	return nil
}

func (c *cli) testNotification() error {
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	n := a.Config().Notify
	if !n.Desktop && n.URL == "" {
		return errors.New("notifications are off. Turn them on with \"stowaway config set notify.desktop true\" or set notify.url")
	}
	if err := a.TestNotify(c.ctx, n); err != nil {
		return err
	}
	c.note("A test message was sent.")
	return nil
}

// configField finds a setting by its dotted JSON name, e.g. "schedule.at".
func configField(cfg *app.Config, key string) (reflect.Value, error) {
	v := reflect.ValueOf(cfg).Elem()
	var valid []string
	for part := range strings.SplitSeq(key, ".") {
		valid = valid[:0]
		found := false
		if v.Kind() == reflect.Struct {
			for i := range v.NumField() {
				name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
				valid = append(valid, name)
				if name == part {
					v, found = v.Field(i), true
					break
				}
			}
		}
		if !found {
			msg := fmt.Sprintf("There is no setting %q.", key)
			if len(valid) > 0 {
				msg += " Choose from: " + strings.Join(valid, ", ") + "."
			}
			return reflect.Value{}, usageError{msg}
		}
	}
	return v, nil
}

func setValue(v reflect.Value, s string) error {
	if v.Type() == reflect.TypeFor[time.Duration]() {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return fmt.Errorf("%q is not a duration such as 48h", s)
		}
		v.SetInt(int64(d))
		return nil
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return fmt.Errorf("%q is not true or false", s)
		}
		v.SetBool(b)
	case reflect.Int:
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return fmt.Errorf("%q is not a whole number of zero or more", s)
		}
		v.SetInt(int64(n))
	case reflect.Float64:
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
			return fmt.Errorf("%q is not a number of zero or more", s)
		}
		v.SetFloat(n)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.String && !strings.HasPrefix(s, "[") {
			list := []string{}
			if s != "" {
				list = strings.Split(s, ",")
			}
			v.Set(reflect.ValueOf(list))
			return nil
		}
		fallthrough
	default:
		p := reflect.New(v.Type())
		if err := json.Unmarshal([]byte(s), p.Interface()); err != nil {
			return fmt.Errorf("give the value as JSON (%v)", err)
		}
		v.Set(p.Elem())
	}
	return nil
}
