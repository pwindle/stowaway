package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"stowaway/internal/app"
	"stowaway/internal/pricing"
	"stowaway/internal/storage"
)

// destSpec is a destination as written in flags.
type destSpec struct {
	plan, typ, name string
	params          map[string]string
	secrets         map[string]string // key -> env:NAME or file:PATH
}

type destFlags struct{ specs []*destSpec }

// last is the destination being described. --plan, --type and --name start a
// new one if the last already has a value for them.
func (d *destFlags) last(started func(*destSpec) bool) *destSpec {
	if n := len(d.specs); n > 0 && (started == nil || !started(d.specs[n-1])) {
		return d.specs[n-1]
	}
	s := &destSpec{params: map[string]string{}, secrets: map[string]string{}}
	d.specs = append(d.specs, s)
	return s
}

func (d *destFlags) register(f *flags) {
	f.Var(funcValue(func(v string) error {
		d.last(func(s *destSpec) bool { return s.plan != "" || s.typ != "" }).plan = v
		return nil
	}), "plan", "a price plan `id` from \"stowaway providers\"; starts a destination")
	f.Var(funcValue(func(v string) error {
		d.last(func(s *destSpec) bool { return s.plan != "" || s.typ != "" }).typ = v
		return nil
	}), "type", "a storage `type` from \"stowaway backends\"; starts a destination")
	f.Var(funcValue(func(v string) error {
		d.last(func(s *destSpec) bool { return s.name != "" }).name = v
		return nil
	}), "name", "a `name` for the destination")
	pair := func(secret bool) funcValue {
		return func(v string) error {
			k, val, ok := strings.Cut(v, "=")
			if !ok || k == "" {
				return fmt.Errorf("write it as key=value")
			}
			s := d.last(nil)
			if secret {
				s.secrets[k] = val
			} else {
				s.params[k] = val
			}
			return nil
		}
	}
	f.Var(pair(false), "param", "a destination setting as `key=value`")
	f.Var(pair(true), "secret", "a credential as `key=env:NAME or key=file:PATH`")
	f.Var(funcValue(func(v string) error { d.last(nil).params["region"] = v; return nil }), "region", "the provider `region`")
}

func hasField(t storage.Type, key string) bool {
	return slices.ContainsFunc(t.Fields, func(f storage.Field) bool { return f.Key == key })
}

func addressField(t storage.Type) string {
	for _, k := range []string{"endpoint", "host", "url"} {
		if hasField(t, k) {
			return k
		}
	}
	return ""
}

// placeholders lists the {names} in a plan's endpoint that only the user knows.
func placeholders(p pricing.Plan) []string {
	var out []string
	for _, name := range []string{"account_id", "account_endpoint", "username"} {
		if strings.Contains(p.EndpointTemplate, "{"+name+"}") {
			out = append(out, name)
		}
	}
	return out
}

// applyPlan turns what the user knows (account ID, user name, region) into the
// backend's settings, in place. It returns the names still missing.
func applyPlan(p pricing.Plan, t storage.Type, params map[string]string) (missing []string, err error) {
	out, missing, err := p.Configure(func(k string) bool { return hasField(t, k) }, params)
	if err != nil {
		return nil, usagef("%v.", err)
	}
	if len(missing) == 0 {
		clear(params)
		maps.Copy(params, out)
	}
	return missing, nil
}

// buildDestinations turns flag specs into destinations, reading the secrets.
func (c *cli) buildDestinations(cat *pricing.Catalog, specs []*destSpec) ([]app.DestinationInput, error) {
	var out []app.DestinationInput
	names := map[string]bool{}
	for _, s := range specs {
		typeName := s.typ
		var plan pricing.Plan
		if s.plan != "" {
			p, ok := cat.Plan(s.plan)
			if !ok {
				return nil, usagef("There is no plan %q; \"stowaway providers\" lists them.", s.plan)
			}
			if p.Unsupported != "" {
				return nil, usagef("Plan %s cannot be used: %s.", p.ID, p.Unsupported)
			}
			plan = p
			if typeName == "" {
				typeName = p.Backend
			}
		}
		if typeName == "" {
			return nil, usagef("Say where to store the backup with --plan or --type.")
		}
		t, ok := storage.Lookup(typeName)
		if !ok {
			return nil, usagef("There is no storage type %q; \"stowaway backends\" lists them.", typeName)
		}
		d := app.DestinationInput{Destination: app.Destination{PlanID: s.plan, Type: typeName, Params: maps.Clone(s.params)}, Secrets: map[string]string{}}
		for _, fl := range t.Fields {
			if _, plain := s.params[fl.Key]; plain && fl.Secret {
				return nil, usagef("%s is a secret; pass it as --secret %s=env:NAME or file:PATH.", fl.Key, fl.Key)
			}
		}
		for _, k := range slices.Sorted(maps.Keys(s.secrets)) {
			v, err := c.readSecret(s.secrets[k])
			if err != nil {
				return nil, fmt.Errorf("--secret %s: %w", k, err)
			}
			d.Secrets[k] = v
		}
		var missing []string
		if s.plan != "" {
			unknown, err := applyPlan(plan, t, d.Params)
			if err != nil {
				return nil, err
			}
			for _, m := range unknown {
				if m == "region" {
					missing = append(missing, "--region "+strings.Join(plan.Regions, "|"))
					continue
				}
				missing = append(missing, "--param "+m+"=...")
			}
		}
		for _, fl := range t.Fields {
			if !fl.Required || d.Params[fl.Key] != "" || d.Secrets[fl.Key] != "" || fl.Default != "" {
				continue
			}
			switch {
			case fl.Secret:
				missing = append(missing, "--secret "+fl.Key+"=env:NAME")
			case fl.Key != addressField(t) || len(missing) == 0:
				missing = append(missing, "--param "+fl.Key+"=...")
			}
		}
		label := s.plan
		if label == "" {
			label = typeName
		}
		if len(missing) > 0 {
			return nil, usagef("%s also needs: %s", label, strings.Join(missing, " "))
		}
		if typeName == "local" {
			d.Params["path"] = c.abs(d.Params["path"])
		}
		d.Name = s.name
		if d.Name == "" {
			d.Name = label
			for i := 2; names[d.Name]; i++ {
				d.Name = fmt.Sprintf("%s-%d", label, i)
			}
		}
		if names[d.Name] {
			return nil, usagef("Two destinations are called %q.", d.Name)
		}
		names[d.Name] = true
		d.SecretKeys = slices.Sorted(maps.Keys(d.Secrets))
		out = append(out, d)
	}
	return out, nil
}

func (c *cli) move(f *flags, args []string) error {
	var d destFlags
	d.register(f)
	split := f.String("split", "", "spread over the destinations as `data+parity`")
	yes := f.Bool("yes", false, "do not ask for confirmation")
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	data, parity, err := parseSplit(*split)
	if err != nil {
		return err
	}
	if len(d.specs) != data+parity {
		return usagef("A %d+%d layout needs %d destinations, each starting with --plan or --type; got %d.", data, parity, data+parity, len(d.specs))
	}
	cat, err := pricing.Load()
	if err != nil {
		return err
	}
	to, err := c.buildDestinations(cat, d.specs)
	if err != nil {
		return err
	}
	if !*yes {
		if !c.inTTY {
			return usagef("Add --yes to move the backup.")
		}
		ok, err := c.confirm("This copies the whole backup to the new storage and switches to it. The old copy is left alone. Continue?")
		if err != nil {
			return err
		}
		if !ok {
			return exitStatus{exitError, "Nothing was moved."}
		}
	}
	return c.jobCommand(*asJSON, func(a *app.App) (*app.Job, error) {
		if err := c.confirmHostKeys(a, to); err != nil {
			return nil, err
		}
		return a.StartMove(to, app.Redundancy{Data: data, Parity: parity})
	})
}

func (c *cli) replace(f *flags, args []string) error {
	var d destFlags
	d.register(f)
	yes := f.Bool("yes", false, "do not ask for confirmation")
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("Name the destination to replace: \"stowaway replace <destination>\".")
	}
	if len(d.specs) > 1 {
		return usagef("Describe one new place; got %d.", len(d.specs))
	}
	described := len(d.specs) == 1 && (d.specs[0].plan != "" || d.specs[0].typ != "")
	if !c.inTTY && !described {
		return usagef("Say where it goes with --plan or --type.")
	}
	name := pos[0]
	a, err := c.open(true)
	if err != nil {
		return err
	}
	defer a.Close()
	cfg := a.Config()
	var names, others []string
	for _, x := range cfg.Destinations {
		names = append(names, x.Name)
		if x.Name != name {
			others = append(others, x.Name)
		}
	}
	switch {
	case len(others) == len(names):
		return usagef("There is no destination %q. This computer has: %s.", name, strings.Join(names, ", "))
	case cfg.Redundancy.Parity == 0:
		return errors.New("this backup is not split so that one destination can be rebuilt from the others. Use \"stowaway move\" instead")
	case !c.inTTY && !*yes:
		return usagef("Add --yes to replace the destination.")
	}
	cat, err := pricing.Load()
	if err != nil {
		return err
	}
	var to app.DestinationInput
	if described {
		list, err := c.buildDestinations(cat, d.specs)
		if err != nil {
			return err
		}
		to = list[0]
	} else {
		if to, err = c.askReplacement(a, cat, cfg, d.specs); err != nil {
			return err
		}
	}
	// A name the user did not choose must not be that of another destination.
	if len(d.specs) == 0 || d.specs[0].name == "" {
		for i, base := 2, to.Name; slices.Contains(others, to.Name); i++ {
			to.Name = fmt.Sprintf("%s-%d", base, i)
		}
	}
	c.note("The other destinations rebuild what %s holds on the new storage (%s), which is then used instead. The old place is not touched.",
		escape(name), escape(to.Name))
	if !*yes {
		ok, err := c.confirm("Continue?")
		if err != nil {
			return err
		}
		if !ok {
			return exitStatus{exitError, "Nothing was replaced."}
		}
	}
	j, err := c.runJob(a, func() (*app.Job, error) {
		list := []app.DestinationInput{to}
		if err := c.confirmHostKeys(a, list); err != nil {
			return nil, err
		}
		return a.StartReplace(name, list[0])
	})
	if err != nil {
		return err
	}
	return c.report(j, *asJSON)
}

// askReplacement asks where a replaced destination goes. given holds settings
// from flags that did not say which storage.
func (c *cli) askReplacement(a *app.App, cat *pricing.Catalog, cfg app.Config, given []*destSpec) (app.DestinationInput, error) {
	var zero app.DestinationInput
	st, err := a.Status(c.ctx)
	if err != nil {
		return zero, err
	}
	gb := 1.0
	if s := st.Stats; s != nil {
		gb = max(gb, float64(s.StoredBytes+s.TrashBytes)/1e9)
	}
	rec, err := a.Recommend(app.RecommendRequest{SizeGB: gb / float64(max(cfg.Redundancy.Data, 1))})
	if err != nil {
		return zero, err
	}
	c.note("Choose a provider that none of your other destinations uses.")
	specs, err := c.chooseStorage(cat, rec, 1)
	if err != nil {
		return zero, err
	}
	spec := specs[0]
	if len(given) == 1 {
		spec.name, spec.params, spec.secrets = given[0].name, given[0].params, given[0].secrets
	}
	d, _, err := c.askReachable(a, cat, spec)
	return d, err
}
