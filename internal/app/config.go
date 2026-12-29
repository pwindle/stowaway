package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"stowaway/internal/repo"
)

const (
	configVersion = 1
	configFile    = "config.json"
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

// defaultConfig holds every setting that has a default.
func defaultConfig() Config {
	return Config{
		Version:    configVersion,
		Schedule:   Schedule{Mode: ScheduleInterval, EveryMinutes: 60},
		Retention:  repo.DefaultPolicy,
		TrashDays:  7,
		VerifyDays: 7,
		VerifyMB:   256,
		RehashDays: 30,
		PriceWatch: true,
		Notify:     Notify{Desktop: true},
		Updates:    UpdatesAuto,
	}
}

func withScheduleDefaults(s Schedule) Schedule {
	if s.Mode == "" {
		s.Mode = ScheduleInterval
	}
	if s.Mode == ScheduleInterval && s.EveryMinutes == 0 {
		s.EveryMinutes = 60
	}
	return s
}

func (s Schedule) validate() error {
	switch s.Mode {
	case ScheduleManual:
	case ScheduleInterval:
		if s.EveryMinutes < 5 || s.EveryMinutes > 60*24*31 {
			return errors.New("the backup interval must be between 5 minutes and 31 days")
		}
	case ScheduleDaily:
		if _, err := time.Parse("15:04", s.At); err != nil || len(s.At) != 5 {
			return fmt.Errorf("the daily backup time %q is not a time such as 02:30", s.At)
		}
	default:
		return fmt.Errorf("unknown schedule mode %q", s.Mode)
	}
	return nil
}

func validateLayout(dests []Destination, r Redundancy) error {
	if len(dests) == 0 {
		return errors.New("at least one destination is needed")
	}
	if r.Data < 1 || r.Parity < 0 || r.Data+r.Parity != len(dests) {
		return fmt.Errorf("a %d+%d layout needs %d destinations, not %d", r.Data, r.Parity, r.Data+r.Parity, len(dests))
	}
	return validatePlaces(dests)
}

func validatePlaces(dests []Destination) error {
	seen := map[string]bool{}
	for _, d := range dests {
		if !nameRE.MatchString(d.Name) {
			return fmt.Errorf("destination name %q must be letters, digits, spaces, dots, dashes or underscores", d.Name)
		}
		if seen[d.Name] {
			return fmt.Errorf("two destinations are called %q", d.Name)
		}
		seen[d.Name] = true
		if d.Type == "" {
			return fmt.Errorf("destination %q has no storage type", d.Name)
		}
	}
	return nil
}

func validateSources(sources []string) error {
	if len(sources) == 0 {
		return errors.New("choose at least one folder to back up")
	}
	for _, s := range sources {
		if !filepath.IsAbs(s) {
			return fmt.Errorf("source %q must be a full path", s)
		}
	}
	return nil
}

func (c *Config) validate() error {
	if err := validateLayout(c.Destinations, c.Redundancy); err != nil {
		return err
	}
	if err := validatePlaces(c.places()); err != nil {
		return err
	}
	if c.RestoreOnly {
		if len(c.Sources) > 0 || c.Schedule.Mode != ScheduleManual || len(c.Copies) > 0 {
			return errRestoreOnly
		}
	} else if err := validateSources(c.Sources); err != nil {
		return err
	}
	if err := c.Schedule.validate(); err != nil {
		return err
	}
	for _, p := range c.Excludes {
		if err := repo.CheckExclude(p); err != nil {
			return err
		}
	}
	switch {
	case c.TrashDays < 1:
		return errors.New("deleted data must be kept for at least 1 day")
	case c.VerifyDays < 0 || c.RehashDays < 0:
		return errors.New("days cannot be negative")
	case c.VerifyDays > 0 && c.VerifyMB < 1:
		return errors.New("the sample check needs a size of at least 1 MB")
	case c.Limits.UploadKBps < 0 || c.Limits.DownloadKBps < 0:
		return errors.New("bandwidth limits cannot be negative")
	case c.MonthlyBudgetUSD < 0:
		return errors.New("the budget cannot be negative")
	case c.Updates != UpdatesAuto && c.Updates != UpdatesNotify && c.Updates != UpdatesOff:
		return fmt.Errorf("updates can be %s, %s or %s, not %q", UpdatesAuto, UpdatesNotify, UpdatesOff, c.Updates)
	}
	return c.Notify.validate()
}

func (c Config) clone() Config {
	b, err := json.Marshal(c)
	if err != nil {
		return c
	}
	var out Config
	if json.Unmarshal(b, &out) != nil {
		return c
	}
	return out
}

func parseConfig(b []byte) (Config, error) {
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return Config{}, fmt.Errorf("the configuration is damaged (the previous version is in %s.bak): %w", configFile, err)
	}
	if head.Version > configVersion {
		return Config{}, fmt.Errorf("the configuration was written by a newer Stowaway (version %d, this one reads %d); please update", head.Version, configVersion)
	}
	c := defaultConfig()
	c.Retention = repo.Policy{} // an explicit empty policy means "keep everything"
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("the configuration is damaged (the previous version is in %s.bak): %w", configFile, err)
	}
	if head.Version < 1 {
		return Config{}, fmt.Errorf("the configuration is damaged (the previous version is in %s.bak): no version", configFile)
	}
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("the configuration is not valid: %w", err)
	}
	c.Schedule.Mode = withScheduleDefaults(c.Schedule).Mode
	return c, nil
}

// reload picks up changes made by another process, such as the command line
// tool while the service is running.
func (a *App) reload() error {
	b, err := readFile(filepath.Join(a.home, configFile))
	a.mu.Lock()
	defer a.mu.Unlock()
	if errors.Is(err, fs.ErrNotExist) {
		a.cfg, a.configured, a.raw = defaultConfig(), false, ""
		return nil
	}
	if err != nil {
		return err
	}
	if string(b) == a.raw {
		return nil
	}
	c, err := parseConfig(b)
	if err != nil {
		return err
	}
	a.cfg, a.configured, a.raw = c, true, string(b)
	a.up.SetRate(int64(c.Limits.UploadKBps) * 1000)
	a.downLim.SetRate(int64(c.Limits.DownloadKBps) * 1000)
	return nil
}

// saveConfig writes c, keeping the previous version as config.json.bak. The
// caller must hold the configuration lock (see editConfig).
func (a *App) saveConfig(c Config) error {
	c.Version = configVersion
	if err := c.validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(a.home, configFile)
	if old, err := readFile(path); err == nil {
		if err := writeFileAtomic(path+".bak", old); err != nil {
			return fmt.Errorf("saving the previous configuration: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeFileAtomic(path, append(b, '\n')); err != nil {
		return fmt.Errorf("saving the configuration: %w", err)
	}
	return nil
}

// editConfig changes the configuration under a lock shared with other processes.
func (a *App) editConfig(edit func(cur Config) (Config, error)) error {
	l, err := waitLock(context.Background(), filepath.Join(a.home, "config.lock"))
	if err != nil {
		return err
	}
	defer l.unlock()
	if err := a.reload(); err != nil {
		return err
	}
	if !a.Configured() {
		return ErrNotConfigured
	}
	c, err := edit(a.Config())
	if err != nil {
		return err
	}
	if err := a.saveConfig(c); err != nil {
		return err
	}
	return a.reload()
}

// UpdateConfig validates and saves settings that can change after setup.
// Destinations, copies, redundancy, and the repo ID are kept as they are.
func (a *App) UpdateConfig(c Config) error {
	err := a.editConfig(func(cur Config) (Config, error) {
		c.Version, c.RepoID, c.SecretRef = cur.Version, cur.RepoID, cur.SecretRef
		c.RestoreOnly = cur.RestoreOnly
		c.Destinations, c.Redundancy, c.Copies = cur.Destinations, cur.Redundancy, cur.Copies
		c.Schedule = withScheduleDefaults(c.Schedule)
		return c, nil
	})
	if err == nil {
		a.emitStatus()
	}
	return err
}

// SuggestedSources returns sensible folders for this computer (the user's home).
func (a *App) SuggestedSources() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return slices.Clip([]string{home})
}
