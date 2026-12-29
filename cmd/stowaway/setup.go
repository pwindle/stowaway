package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/backupapp"
	"stowaway/internal/crypto"
	"stowaway/internal/pricing"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
	"stowaway/internal/storage/sftpstore"
)

type setupOptions struct {
	dest                           destFlags
	sources, excludes              list
	nonInteractive, existing       bool
	replace, restoreOnly           bool
	kit                            string
	passphrase, recovery           string // env: or file: references
	history, copyTo                string
	fromBackblaze                  bool
	from                           string // another backup program
	keyFile, split                 string
	schedule, at                   string
	onlyOnAC, asJSON, scheduleSet  bool
	data, parity                   int
	passphraseValue, recoveryValue string
}

// parseSchedule reads manual, hourly, daily or "every:4h".
func parseSchedule(mode, at string, onlyOnAC bool) (app.Schedule, error) {
	s := app.Schedule{OnlyOnAC: onlyOnAC}
	bad := usagef("--schedule is manual, hourly, daily or every:<duration> such as every:4h.")
	switch {
	case mode == app.ScheduleManual:
		s.Mode = app.ScheduleManual
	case mode == "hourly":
		s.Mode, s.EveryMinutes = app.ScheduleInterval, 60
	case mode == app.ScheduleDaily:
		if at == "" {
			at = "02:00"
		}
		t, err := time.Parse("15:04", at)
		if err != nil {
			return s, usagef("--at is a time of day such as 02:30.")
		}
		s.Mode, s.At = app.ScheduleDaily, t.Format("15:04")
	case strings.HasPrefix(mode, "every:"):
		d, err := time.ParseDuration(mode[len("every:"):])
		if err != nil || d < 5*time.Minute {
			return s, bad
		}
		s.Mode, s.EveryMinutes = app.ScheduleInterval, int(d.Minutes())
	default:
		return s, bad
	}
	return s, nil
}

func (c *cli) setup(f *flags, args []string) error {
	var o setupOptions
	o.dest.register(f)
	f.Var(&o.sources, "source", "a `folder` to back up (repeatable)")
	f.Var(&o.excludes, "exclude", "a `pattern` to leave out (repeatable)")
	f.BoolVar(&o.nonInteractive, "non-interactive", false, "never ask; take everything from flags")
	f.BoolVar(&o.existing, "existing", false, "connect to a backup that already exists")
	f.BoolVar(&o.restoreOnly, "restore-only", false, "connect to an existing backup only to get files back; nothing in it is changed")
	f.StringVar(&o.kit, "kit", "", "with --restore-only, a recovery kit `file` that says where the backup is")
	f.BoolVar(&o.replace, "replace", false, "replace the current setup of this computer")
	f.StringVar(&o.passphrase, "passphrase", "", "the passphrase as `env:NAME or file:PATH`")
	f.StringVar(&o.recovery, "recovery-key", "", "with --existing, the recovery key as `env:NAME or file:PATH`")
	f.StringVar(&o.keyFile, "recovery-key-file", "", "write the new recovery key to this new `file`")
	f.StringVar(&o.split, "split", "", "spread over providers as `data+parity`, e.g. 2+1")
	f.StringVar(&o.schedule, "schedule", "daily", "manual, hourly, daily or every:4h")
	f.StringVar(&o.at, "at", "", "time of a daily backup, default 02:00")
	f.BoolVar(&o.onlyOnAC, "only-on-ac", false, "back up only on mains power")
	f.StringVar(&o.history, "history", "", "how long to keep old versions, a `choice` of "+historyIDs()+" (default "+app.DefaultHistory+", or "+app.KeepHistory+" with --existing)")
	f.BoolVar(&o.fromBackblaze, "from-backblaze", false, "the same as --from backblaze")
	f.StringVar(&o.from, "from", "", "back up and leave out what another `program` does: backblaze, file-history or duplicati")
	f.StringVar(&o.copyTo, "copy-to", "", "also keep a second copy in this `folder`, e.g. on a USB drive")
	f.BoolVar(&o.asJSON, "json", false, "print the result as JSON")
	if err := f.none(args); err != nil {
		return err
	}
	f.Visit(func(fl *flag.Flag) {
		if fl.Name == "schedule" || fl.Name == "at" || fl.Name == "only-on-ac" {
			o.scheduleSet = true
		}
	})
	if o.fromBackblaze {
		o.from = app.Backblaze
	}
	if o.from != "" && len(o.sources) > 0 {
		return usagef("Use either --source or --from, not both.")
	}
	var err error
	if o.history != "" {
		if _, err := historyChoice(o.history); err != nil {
			return err
		}
	}
	if o.data, o.parity, err = parseSplit(o.split); err != nil {
		return err
	}
	schedule, err := parseSchedule(o.schedule, o.at, o.onlyOnAC)
	if err != nil {
		return err
	}
	if o.passphrase != "" {
		if o.passphraseValue, err = c.readSecret(o.passphrase); err != nil {
			return err
		}
	}
	if o.recovery != "" {
		if o.recoveryValue, err = c.readSecret(o.recovery); err != nil {
			return err
		}
	}
	if o.kit != "" && !o.restoreOnly {
		return usagef("--kit goes with --restore-only.")
	}
	if o.restoreOnly {
		if len(o.sources) > 0 || o.from != "" || o.copyTo != "" {
			return usagef("With --restore-only this computer is not backed up: leave out --source, --from and --copy-to.")
		}
		return c.setupRestore(&o)
	}
	if !o.nonInteractive && !c.inTTY {
		return usagef("setup asks questions and needs a terminal. For scripts use --non-interactive.")
	}
	cat, err := pricing.Load()
	if err != nil {
		return err
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	defer a.Close()
	if a.Configured() && !o.replace {
		return errors.New("this computer is already set up. Use \"stowaway move\" to change storage, \"stowaway config set\" for settings, or add --replace to start over")
	}
	if o.from != "" {
		s, err := a.BackupAppSettings(o.from)
		if errors.Is(err, repo.ErrNotFound) {
			return usagef("--from takes backblaze, file-history or duplicati.")
		}
		if err != nil {
			return err
		}
		c.takeSettings(&o, s)
	}
	if o.nonInteractive {
		return c.setupScripted(a, cat, &o, schedule)
	}
	return c.wizard(a, cat, &o, schedule)
}

// setupRestore connects to an existing backup to get files back.
func (c *cli) setupRestore(o *setupOptions) error {
	if o.passphraseValue != "" && o.recoveryValue != "" {
		return usagef("Give either --passphrase or --recovery-key.")
	}
	cat, err := pricing.Load()
	if err != nil {
		return err
	}
	var dests []app.DestinationInput
	if o.kit != "" {
		b, err := os.ReadFile(c.abs(o.kit))
		if err != nil {
			return err
		}
		k, err := app.ParseKit(string(b))
		if err != nil {
			return err
		}
		dests, o.data, o.parity = k.Destinations, k.Redundancy.Data, k.Redundancy.Parity
		// Flags add what is not in the kit, in the same order.
		for i, s := range o.dest.specs {
			if i >= len(dests) || s.plan != "" || s.typ != "" {
				return usagef("The kit says where the backup is; only add --param and --secret to it.")
			}
			for key, v := range s.params {
				dests[i].Params[key] = v
			}
			for key, ref := range s.secrets {
				if dests[i].Secrets[key], err = c.readSecret(ref); err != nil {
					return err
				}
			}
		}
	} else {
		if len(o.dest.specs) != o.data+o.parity {
			return usagef("Say where the backup is with --kit, or with --plan or --type.")
		}
		if dests, err = c.buildDestinations(cat, o.dest.specs); err != nil {
			return err
		}
	}
	if o.passphraseValue == "" && o.recoveryValue == "" {
		if o.nonInteractive || !c.inTTY {
			return usagef("Give the passphrase with --passphrase, or the recovery key with --recovery-key.")
		}
		if o.passphraseValue, err = c.askSecret("Passphrase"); err != nil {
			return err
		}
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	defer a.Close()
	req := o.request(dests, nil, app.Schedule{})
	req.Existing, req.RestoreOnly = true, true
	res, err := a.Setup(c.ctx, req)
	if err != nil {
		return fmt.Errorf("%w%s", err, hostKeyHint(err))
	}
	out := setupOutput{RepoID: res.RepoID, Snapshots: res.Snapshots}
	for _, d := range dests {
		out.Destinations = append(out.Destinations, d.Name)
	}
	if o.asJSON {
		return c.printJSON(out)
	}
	c.say("Connected. There are %d backups. This computer only reads them.", res.Snapshots)
	c.say("Get everything back with \"stowaway restore --to <folder> /\", or look around with \"stowaway ls\".")
	return nil
}

func (c *cli) kit(f *flags, args []string) error {
	asJSON := f.Bool("json", false, "print the kit as JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("Give at most one file to write the kit to.")
	}
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	k, err := a.RecoveryKit(c.ctx, nil)
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		file, err := os.OpenFile(c.abs(pos[0]), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // never over something else
		if err != nil {
			return err
		}
		_, err = file.WriteString(k.Text)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		c.note("Saved the recovery kit to %s. Your passphrase is not in it: keep that, too.", escape(pos[0]))
	}
	if *asJSON {
		return c.printJSON(k)
	}
	if len(pos) == 0 {
		c.say("%s", strings.ReplaceAll(k.Text, "\r\n", "\n"))
	}
	return nil
}

type setupOutput struct {
	RepoID          string   `json:"repo_id"`
	Destinations    []string `json:"destinations"`
	Snapshots       int      `json:"snapshots"`
	RecoveryKeyFile string   `json:"recovery_key_file,omitempty"`
	Copy            string   `json:"copy,omitempty"` // added with --copy-to
}

func historyIDs() string {
	var ids []string
	for _, h := range app.HistoryChoices() {
		ids = append(ids, h.ID)
	}
	return strings.Join(ids, ", ")
}

// historyChoice finds a choice; "" means the default one.
func historyChoice(id string) (app.HistoryChoice, error) {
	if id == "" {
		id = app.DefaultHistory
	}
	for _, h := range app.HistoryChoices() {
		if h.ID == id {
			return h, nil
		}
	}
	return app.HistoryChoice{}, usagef("There is no history choice %q; the choices are %s.", id, historyIDs())
}

// withHistory is the storage that bytes of files take with their old versions.
func withHistory(bytes int64, h app.HistoryChoice) int64 {
	return bytes + int64(float64(bytes)*float64(h.ExtraPercent)/100)
}

func (c *cli) takeSettings(o *setupOptions, s *backupapp.Settings) {
	o.sources = s.Sources
	o.excludes = appendNew(o.excludes, s.Excludes...)
	for _, n := range s.Notes {
		c.note("Note: %s", escape(n))
	}
}

// addFirstCopy adds the copy asked for with --copy-to and returns its name.
func (c *cli) addFirstCopy(a *app.App, o *setupOptions) (string, error) {
	if o.copyTo == "" {
		return "", nil
	}
	path := c.abs(o.copyTo)
	d := localCopy(copyName(path, placeNames(a.Config())), path)
	if err := a.AddCopy(c.ctx, d); err != nil {
		return "", fmt.Errorf("setup is done, but the copy could not be added: %v. Try again with \"stowaway copy add\"", err)
	}
	c.copyAdded(d.Name)
	return d.Name, nil
}

func (c *cli) scan(a *app.App, sources, excludes []string) (*app.ScanResult, error) {
	p := c.newProgress()
	defer p.clear()
	return a.Scan(c.ctx, sources, excludes, p.update)
}

func (c *cli) sources(list []string) ([]string, error) {
	var out []string
	for _, s := range list {
		p := c.abs(s)
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("cannot back up %s: %w", s, err)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (c *cli) setupScripted(a *app.App, cat *pricing.Catalog, o *setupOptions, schedule app.Schedule) error {
	switch {
	case o.existing && (o.passphraseValue == "") == (o.recoveryValue == ""):
		return usagef("With --existing give exactly one of --passphrase or --recovery-key.")
	case !o.existing && o.passphraseValue == "":
		return usagef("Give the passphrase with --passphrase env:NAME or file:PATH.")
	case !o.existing && o.keyFile == "":
		return usagef("Give --recovery-key-file: the recovery key is written there and cannot be shown again.")
	case !o.existing && len(o.sources) == 0:
		return usagef("Name at least one --source folder.")
	}
	if !o.existing {
		if err := crypto.CheckPassphrase(o.passphraseValue); err != nil {
			return err
		}
	}
	sources, err := c.sources(o.sources)
	if err != nil {
		return err
	}

	// Without --plan or --type, the cheapest plan is chosen.
	specs := o.dest.specs
	if !slices.ContainsFunc(specs, func(s *destSpec) bool { return s.plan != "" || s.typ != "" }) {
		if o.existing {
			return usagef("With --existing say where the backup is with --plan or --type.")
		}
		scan, err := c.scan(a, sources, o.excludes)
		if err != nil {
			return err
		}
		kept, err := historyChoice(o.history)
		if err != nil {
			return err
		}
		stored := withHistory(scan.Bytes, kept)
		rec, err := a.Recommend(app.RecommendRequest{SizeGB: float64(stored) / 1e9, Data: o.data, Parity: o.parity})
		if err != nil {
			return err
		}
		size := formatSize(scan.Bytes)
		if kept.ExtraPercent > 0 {
			size += fmt.Sprintf(" (%s with old versions, history %s)", formatSize(stored), kept.ID)
		}
		c.note("Cheapest for %s: %s per month. %s", size, money(rec.MonthlyUSD), escape(rec.Why))
		for i, r := range rec.Best {
			if i >= len(specs) {
				specs = append(specs, &destSpec{params: map[string]string{}, secrets: map[string]string{}})
			}
			specs[i].plan = r.Plan.ID
		}
	}
	if len(specs) != o.data+o.parity {
		return usagef("A %d+%d layout needs %d destinations; got %d.", o.data, o.parity, o.data+o.parity, len(specs))
	}
	dests, err := c.buildDestinations(cat, specs)
	if err != nil {
		return err
	}

	var file *keyFile
	defer func() { file.discard() }()
	if !o.existing {
		if file, err = c.newKeyFile(o.keyFile); err != nil {
			return err
		}
	}
	for _, d := range dests {
		exists, err := a.TestDestination(c.ctx, d)
		if err != nil {
			return fmt.Errorf("%s: %w%s", d.Name, err, hostKeyHint(err))
		}
		if exists && !o.existing {
			return fmt.Errorf("%s already holds a Stowaway backup; add --existing to connect to it, or choose an empty place", d.Name)
		}
		if !exists && o.existing && o.parity == 0 {
			return fmt.Errorf("%s holds no Stowaway backup; check the folder or bucket", d.Name)
		}
	}
	res, err := a.Setup(c.ctx, o.request(dests, sources, schedule))
	if err != nil {
		return err
	}
	out := setupOutput{RepoID: res.RepoID, Snapshots: res.Snapshots}
	for _, d := range dests {
		out.Destinations = append(out.Destinations, d.Name)
	}
	if file != nil {
		file.write(c, res.RecoveryKey)
		out.RecoveryKeyFile = file.path
	}
	var copyErr error
	out.Copy, copyErr = c.addFirstCopy(a, o)
	if o.asJSON {
		return errors.Join(c.printJSON(out), copyErr)
	}
	c.say("Set up. Backups go to %s.", escape(strings.Join(out.Destinations, ", ")))
	if o.existing {
		c.say("Connected to an existing backup with %d backups.", res.Snapshots)
		if o.history == "" {
			c.say("No old versions are deleted until you choose a history, for example with \"stowaway config set history long\".")
		}
	}
	return copyErr
}

func (o *setupOptions) request(dests []app.DestinationInput, sources []string, schedule app.Schedule) app.SetupRequest {
	return app.SetupRequest{
		Destinations: dests, Redundancy: app.Redundancy{Data: o.data, Parity: o.parity},
		Existing: o.existing, Passphrase: o.passphraseValue, RecoveryKey: o.recoveryValue,
		Sources: sources, Excludes: o.excludes, Schedule: schedule, Replace: o.replace, History: o.history,
	}
}

func hostKeyHint(err error) string {
	var unknown *sftpstore.UnknownHostKeyError
	if errors.As(err, &unknown) {
		return ". Compare the fingerprint with your provider, then add --param host_key=" + unknown.Fingerprint
	}
	return ""
}

// confirmHostKeys tests each destination, asking about unknown SFTP host keys
// and recording the accepted fingerprint.
func (c *cli) confirmHostKeys(a *app.App, dests []app.DestinationInput) error {
	for i := range dests {
		if _, err := c.testDestination(a, &dests[i]); err != nil {
			return fmt.Errorf("%s: %w%s", dests[i].Name, err, hostKeyHint(err))
		}
	}
	return nil
}

func (c *cli) testDestination(a *app.App, d *app.DestinationInput) (bool, error) {
	exists, err := a.TestDestination(c.ctx, *d)
	var unknown *sftpstore.UnknownHostKeyError
	if !errors.As(err, &unknown) || !c.inTTY {
		return exists, err
	}
	c.note("\nThe server %s is new to this computer. Its key fingerprint is:\n\n    %s\n", escape(unknown.Host), escape(unknown.Fingerprint))
	c.note("Compare it with the fingerprint your provider publishes.")
	ok, cerr := c.confirm("Do they match?")
	if cerr != nil || !ok {
		return false, errors.Join(cerr, errors.New("the server key was not accepted, so nothing was sent"))
	}
	if d.Params == nil {
		d.Params = map[string]string{}
	}
	d.Params["host_key"] = unknown.Fingerprint
	return a.TestDestination(c.ctx, *d)
}

// askSources returns the folders to back up.
func (c *cli) askSources(a *app.App) ([]string, error) {
	suggested := a.SuggestedSources()
	c.note("Which folders should be backed up? Enter one per line, and an empty line to finish.")
	if len(suggested) > 0 {
		c.note("An empty first line selects: %s", escape(strings.Join(suggested, ", ")))
	}
	var chosen []string
	for {
		s, err := c.ask("Folder", "")
		if err != nil {
			return nil, err
		}
		s = strings.Trim(s, `"`) // as pasted from Explorer
		if s == "" {
			if len(chosen) == 0 {
				chosen = suggested
			}
			if len(chosen) > 0 {
				return c.sources(chosen)
			}
			continue
		}
		if _, err := os.Stat(c.abs(s)); err != nil {
			c.note("Cannot use that folder: %s", escape(err.Error()))
			continue
		}
		chosen = append(chosen, s)
	}
}

const offered = 5

// chooseStorage shows the recommendation and returns one spec per destination.
func (c *cli) chooseStorage(cat *pricing.Catalog, rec *app.Recommendation, n int) ([]*destSpec, error) {
	var names []string
	for _, r := range rec.Best {
		names = append(names, r.Plan.Provider+" "+r.Plan.Name)
	}
	c.note("\nRecommended: %s, about %s per month (%s per year).", strings.Join(names, " + "), money(rec.MonthlyUSD), money(rec.MonthlyUSD*12))
	c.note("Why: %s", escape(rec.Why))
	for _, ref := range rec.References {
		c.note("For comparison, %s is %s per month.", ref.Name, money(ref.MonthlyUSD))
	}
	c.note("Prices from the catalog of %s.\n", rec.CatalogDate)

	var alternatives []pricing.Ranked
	for _, r := range rec.Ranking {
		if r.Excluded == "" && len(alternatives) < offered {
			alternatives = append(alternatives, r)
		}
	}
	specs := make([]*destSpec, 0, n)
	for i := range n {
		def := ""
		if i < len(rec.Best) {
			def = rec.Best[i].Plan.ID
		}
		if i == 0 {
			c.note("Choose a number, a plan ID, or your own storage (%s):", typeNames())
			for j, r := range alternatives {
				c.note("  %d  %-22s %s per month, full restore %s  (%s)", j+1, r.Plan.ID, money(r.Cost.TotalUSD), money(r.FullRestoreUSD), r.Plan.Provider)
			}
		}
		for {
			question := "Storage"
			if n > 1 {
				question = fmt.Sprintf("Storage %d of %d", i+1, n)
			}
			s, err := c.ask(question, def)
			if err != nil {
				return nil, err
			}
			spec := &destSpec{params: map[string]string{}, secrets: map[string]string{}}
			if k, err := strconv.Atoi(s); err == nil && k >= 1 && k <= len(alternatives) {
				spec.plan = alternatives[k-1].Plan.ID
			} else if _, ok := storage.Lookup(s); ok {
				spec.typ = s
			} else if p, ok := cat.Plan(s); ok && p.Unsupported == "" {
				spec.plan = s
			} else {
				c.note("That is not a number from the list, a plan ID or a storage type.")
				continue
			}
			specs = append(specs, spec)
			break
		}
	}
	return specs, nil
}

func typeNames() string {
	var names []string
	for _, t := range storage.Types() {
		names = append(names, t.Name)
	}
	return strings.Join(names, ", ")
}

// askDestination asks for the settings and credentials of one destination.
// prev holds earlier answers, offered again as defaults.
func (c *cli) askDestination(cat *pricing.Catalog, spec *destSpec, prev *app.DestinationInput) (app.DestinationInput, error) {
	var zero app.DestinationInput
	plan, hasPlan := cat.Plan(spec.plan)
	typeName := spec.typ
	if typeName == "" {
		typeName = plan.Backend
	}
	t, ok := storage.Lookup(typeName)
	if !ok {
		return zero, fmt.Errorf("this build has no %q storage", typeName)
	}
	label := spec.plan
	if label == "" {
		label = typeName
	}
	d := app.DestinationInput{
		Destination: app.Destination{Name: label, PlanID: spec.plan, Type: typeName, Params: map[string]string{}},
		Secrets:     map[string]string{},
	}
	if spec.name != "" {
		d.Name = spec.name
	}
	for k, v := range spec.params {
		d.Params[k] = v
	}
	old := func(k string) string {
		if prev == nil {
			return ""
		}
		if v := prev.Params[k]; v != "" {
			return v
		}
		return prev.Secrets[k]
	}
	ask := func(key, question, def string, required bool) error {
		if d.Params[key] != "" {
			return nil
		}
		if v := old(key); v != "" {
			def = v
		}
		for {
			v, err := c.ask(question, def)
			if err != nil {
				return err
			}
			if v != "" || !required {
				if v != "" {
					d.Params[key] = v
				}
				return nil
			}
		}
	}
	c.note("\n%s", t.Title)
	if hasPlan {
		c.note("Create an account: %s\nCreate access keys: %s", plan.SignupURL, plan.KeysURL)
		needsRegion := plan.DefaultRegion == "" && strings.Contains(plan.EndpointTemplate, "{region}")
		if needsRegion || len(plan.Regions) > 1 && hasField(t, "region") {
			if err := ask("region", "Region ("+strings.Join(plan.Regions, ", ")+")", plan.DefaultRegion, needsRegion); err != nil {
				return zero, err
			}
		}
		questions := map[string]string{"account_id": "Account ID", "account_endpoint": "Endpoint shown in your account", "username": "Storage user name"}
		for _, name := range placeholders(plan) {
			if err := ask(name, questions[name], "", true); err != nil {
				return zero, err
			}
		}
		if missing, err := applyPlan(plan, t, d.Params); err != nil {
			return zero, err
		} else if len(missing) > 0 {
			return zero, fmt.Errorf("the plan needs %s", strings.Join(missing, ", "))
		}
	} else if t.Help != "" {
		c.note("%s", t.Help)
	}
	for _, fl := range t.Fields {
		if d.Params[fl.Key] != "" || d.Secrets[fl.Key] != "" {
			continue
		}
		// A plan already answers the technical settings.
		if hasPlan && !fl.Required && !fl.Secret {
			continue
		}
		question := fl.Label
		if fl.Help != "" {
			c.note("  %s", fl.Help)
		}
		if !fl.Required {
			question += " (optional)"
		}
		if !fl.Secret {
			if err := ask(fl.Key, question, fl.Default, fl.Required); err != nil {
				return zero, err
			}
			continue
		}
		if fl.Key == "private_key" {
			path, err := c.ask("Private key file (optional)", "")
			if err != nil {
				return zero, err
			}
			if path != "" {
				v, err := c.readSecret("file:" + strings.Trim(path, `"`))
				if err != nil {
					c.note("%s", escape(err.Error()))
				} else {
					d.Secrets[fl.Key] = v
				}
			}
			continue
		}
		for {
			v, err := c.askSecret(question)
			if err != nil {
				return zero, err
			}
			if v == "" {
				v = old(fl.Key)
			}
			if v != "" {
				d.Secrets[fl.Key] = v
			}
			if v != "" || !fl.Required {
				break
			}
		}
	}
	for k, ref := range spec.secrets {
		v, err := c.readSecret(ref)
		if err != nil {
			return zero, err
		}
		d.Secrets[k] = v
	}
	if typeName == "local" {
		d.Params["path"] = c.abs(strings.Trim(d.Params["path"], `"`))
	}
	for k := range d.Secrets {
		d.SecretKeys = append(d.SecretKeys, k)
	}
	slices.Sort(d.SecretKeys)
	return d, nil
}

// askReachable asks for one destination until it can be reached, and reports
// whether there is a backup already.
func (c *cli) askReachable(a *app.App, cat *pricing.Catalog, spec *destSpec) (app.DestinationInput, bool, error) {
	var zero app.DestinationInput
	var prev *app.DestinationInput
	for {
		d, err := c.askDestination(cat, spec, prev)
		if err != nil {
			return zero, false, err
		}
		c.note("Testing the connection.")
		exists, err := c.testDestination(a, &d)
		if err == nil {
			c.note("The connection works.")
			return d, exists, nil
		}
		if c.ctx.Err() != nil || errors.Is(err, errNoInput) {
			return zero, false, err
		}
		c.note("The test failed: %s", escape(err.Error()))
		ok, cerr := c.confirm("Enter the details again?")
		if cerr != nil || !ok {
			return zero, false, errors.Join(cerr, errors.New("stopped; nothing was saved"))
		}
		prev = &d
		spec.params, spec.secrets = map[string]string{}, map[string]string{}
	}
}

func (c *cli) wizard(a *app.App, cat *pricing.Catalog, o *setupOptions, schedule app.Schedule) error {
	c.note("Stowaway encrypts your files on this computer before they leave it.\n")
	var sources []string
	var err error
	if len(o.sources) == 0 {
		if err := c.offerOtherApps(a, o); err != nil {
			return err
		}
	}
	if len(o.sources) > 0 {
		sources, err = c.sources(o.sources)
	} else {
		sources, err = c.askSources(a)
	}
	if err != nil {
		return err
	}

	c.note("\nMeasuring the folders.")
	if err := c.offerGroups(a, o, sources); err != nil {
		return err
	}
	if o.history == "" {
		if err := c.askHistory(o); err != nil {
			return err
		}
	}
	kept, err := historyChoice(o.history)
	if err != nil {
		return err
	}

	specs := o.dest.specs
	if !slices.ContainsFunc(specs, func(s *destSpec) bool { return s.plan != "" || s.typ != "" }) {
		scan, err := c.scan(a, sources, o.excludes)
		if err != nil {
			return err
		}
		c.note("%d files, %s.", scan.Files, formatSize(scan.Bytes))
		if scan.CloudOnly > 0 {
			c.note("%d online-only cloud files are not downloaded or backed up.", scan.CloudOnly)
		}
		stored := withHistory(scan.Bytes, kept)
		if kept.ExtraPercent > 0 {
			c.note("With old versions (history %s) that is about %s of storage.", kept.ID, formatSize(stored))
		}
		rec, err := a.Recommend(app.RecommendRequest{SizeGB: float64(stored) / 1e9, Data: o.data, Parity: o.parity})
		if err != nil {
			return err
		}
		if specs, err = c.chooseStorage(cat, rec, o.data+o.parity); err != nil {
			return err
		}
	}
	if len(specs) != o.data+o.parity {
		return usagef("A %d+%d layout needs %d destinations; got %d.", o.data, o.parity, o.data+o.parity, len(specs))
	}

	var dests []app.DestinationInput
	found := 0
	names := map[string]bool{}
	for _, spec := range specs {
		d, exists, err := c.askReachable(a, cat, spec)
		if err != nil {
			return err
		}
		for i, base := 2, d.Name; names[d.Name]; i++ {
			d.Name = fmt.Sprintf("%s-%d", base, i)
		}
		if exists {
			found++
		}
		names[d.Name] = true
		dests = append(dests, d)
	}

	if found > 0 && !o.existing {
		ok, err := c.confirm("This storage already holds a Stowaway backup. Connect to it?")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("setup stopped; choose an empty folder or bucket for a new backup")
		}
		o.existing = true
	}
	if found == 0 && o.existing {
		return errors.New("there is no Stowaway backup at that place; check the folder or bucket")
	}

	switch {
	case o.passphraseValue != "" || o.recoveryValue != "":
	case o.existing:
		v, err := c.askSecret("Passphrase or recovery key of the existing backup")
		if err != nil {
			return err
		}
		if _, err := crypto.ParseRecoveryKey(v); err == nil {
			o.recoveryValue = v
		} else {
			o.passphraseValue = v
		}
	default:
		if o.passphraseValue, err = c.choosePassphrase(); err != nil {
			return err
		}
	}

	var file *keyFile
	defer func() { file.discard() }()
	if o.keyFile != "" && !o.existing {
		if file, err = c.newKeyFile(o.keyFile); err != nil {
			return err
		}
	}
	res, err := a.Setup(c.ctx, o.request(dests, sources, schedule))
	if err != nil {
		return err
	}
	if res.RecoveryKey != "" {
		if file != nil {
			file.write(c, res.RecoveryKey)
		} else if err := c.showRecoveryKey(res.RecoveryKey, randomIndex()); err != nil {
			return err
		}
	}
	if o.existing {
		c.note("Connected. The backup holds %d backups.", res.Snapshots)
	}
	copied, copyErr := c.addFirstCopy(a, o)

	if !o.scheduleSet {
		if err := c.askSchedule(a); err != nil {
			return err
		}
	}
	if o.asJSON {
		out := setupOutput{RepoID: res.RepoID, Snapshots: res.Snapshots, Copy: copied}
		for _, d := range dests {
			out.Destinations = append(out.Destinations, d.Name)
		}
		if file != nil {
			out.RecoveryKeyFile = file.path
		}
		return errors.Join(c.printJSON(out), copyErr)
	}
	c.note("\nSetup is complete.\nRun \"stowaway backup\" for the first backup.\n" +
		"Scheduled backups run while the service runs: \"stowaway serve --background\" now, \"stowaway autostart on\" at every login.")
	return copyErr
}

// offerOtherApps takes over the folders of another backup program if the user wants.
func (c *cli) offerOtherApps(a *app.App, o *setupOptions) error {
	for _, other := range a.BackupApps() {
		s, err := a.BackupAppSettings(other.ID)
		if err != nil {
			c.note("%s", escape(capitalize(err.Error())))
			continue
		}
		c.note("%s is on this computer. It backs up %s with %d exclusion rules.", other.Name, escape(strings.Join(s.Sources, ", ")), len(s.Excludes))
		ok, err := c.confirm("Back up and leave out the same?")
		if err != nil {
			return err
		}
		if ok {
			c.takeSettings(o, s)
			return nil
		}
	}
	return nil
}

// The groups that setup asks about. The others need more thought.
var askedGroups = []string{"games", "ai_models", "blockchain", "build"}

func (c *cli) offerGroups(a *app.App, o *setupOptions, sources []string) error {
	u, err := c.measureUsage(a, sources, o.excludes, false)
	if err != nil {
		return err
	}
	for _, g := range u.Groups {
		if g.LeftOut || g.Files == 0 || !slices.Contains(askedGroups, g.ID) {
			continue
		}
		c.note("\n%s: %s in %d files.\n%s", g.Name, formatSize(g.Bytes), g.Files, g.Help)
		ok, err := c.confirm("Leave them out?")
		if err != nil {
			return err
		}
		if ok {
			o.excludes = append(o.excludes, repo.GroupPrefix+g.ID)
		}
	}
	return nil
}

func (c *cli) askHistory(o *setupOptions) error {
	c.note("\nHow long should old versions of files be kept?")
	for _, h := range app.HistoryChoices() {
		c.note("  %-8s %s. %s", h.ID, h.Name, h.Help)
	}
	usual := app.DefaultHistory
	if o.existing {
		usual = app.KeepHistory
		c.note("A shorter history also deletes older versions of the other computers in this backup.")
	}
	for {
		s, err := c.ask("History", usual)
		if err != nil {
			return err
		}
		if _, err := historyChoice(s); err != nil {
			c.note("%s", escape(err.Error()))
			continue
		}
		o.history = s
		return nil
	}
}

func (c *cli) askSchedule(a *app.App) error {
	for {
		mode, err := c.ask("\nBack up how often? daily, hourly, every:4h or manual", app.ScheduleDaily)
		if err != nil {
			return err
		}
		at := ""
		if mode == app.ScheduleDaily {
			if at, err = c.ask("At what time", "02:00"); err != nil {
				return err
			}
		}
		s, err := parseSchedule(mode, at, false)
		if err != nil {
			c.note("%s", err)
			continue
		}
		cfg := a.Config()
		cfg.Schedule = s
		return a.UpdateConfig(cfg)
	}
}
