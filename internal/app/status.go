package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"stowaway/internal/repo"
)

const staleMinimum = 48 * time.Hour

// unverifiedAfter is how long a backup may go without a good check.
func unverifiedAfter(cfg Config) time.Duration {
	if cfg.VerifyDays == 0 {
		return 1<<63 - 1 // the user does not want checks
	}
	return time.Duration(max(3*cfg.VerifyDays, 21)) * 24 * time.Hour
}

// Status is the overview shown on the dashboard. It does not contact storage.
func (a *App) Status(ctx context.Context) (*Status, error) {
	s := &Status{Version: repo.Version, Problems: []string{}, Codes: []string{}, Destinations: []string{}, Members: []Member{}, Copies: []CopyStatus{}}
	cfg, err := a.config()
	if errors.Is(err, ErrNotConfigured) {
		s.Problems = append(s.Problems, sentence(err.Error()))
		s.Codes = append(s.Codes, ProblemNotConfigured)
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	st := a.loadState()
	now := a.now()
	s.RestoreOnly = cfg.RestoreOnly
	s.Configured, s.Simple, s.Redundancy, s.Paused = true, cfg.Simple, cfg.Redundancy, st.Paused
	down := maps.Clone(st.Down)
	if down == nil {
		down = map[string]string{}
	}
	maps.Copy(down, a.downNow())
	for _, d := range cfg.Destinations {
		s.Destinations = append(s.Destinations, d.Name)
		_, behind := st.Behind[d.Name]
		s.Members = append(s.Members, Member{Name: d.Name, Type: d.Type, PlanID: d.PlanID, Down: down[d.Name], Behind: behind})
	}
	s.Copies = copyStatus(cfg, st)
	s.LastBackup, s.LastVerified = st.LastBackup, st.LastVerified
	s.Stats, s.StatsTime = st.Stats, st.StatsTime
	if !st.Paused {
		if next := nextBackup(cfg.Schedule, st, now); !next.IsZero() {
			if next.Before(now) {
				next = now
			}
			s.NextBackup = next
		}
	}
	s.Running = a.runningJob()

	// Problems, most important first.
	add := func(code, format string, args ...any) {
		s.Codes = append(s.Codes, code)
		s.Problems = append(s.Problems, fmt.Sprintf(format, args...))
	}
	if st.CheckFailed != "" {
		add(ProblemVerifyFailed, "The backup is damaged: a check found %s. Run a full check; with several destinations, heal first.", st.CheckFailed)
	}
	if st.Alarm != nil {
		s.Alarm = &st.Alarm.Alarm
		add(ProblemSuspicious, "%s", st.Alarm.text())
	}
	if st.Vanished != nil {
		add(ProblemVanished, "%s", st.Vanished.text())
	}
	interval := time.Duration(0)
	switch cfg.Schedule.Mode {
	case ScheduleInterval:
		interval = time.Duration(cfg.Schedule.EveryMinutes) * time.Minute
	case ScheduleDaily:
		interval = 24 * time.Hour
	}
	switch {
	case cfg.RestoreOnly:
		// nothing is expected of this computer
	case st.LastSuccess.IsZero():
		add(ProblemNeverBackedUp, "Nothing has been backed up from this computer yet.")
	case now.Before(st.LastSuccess.Add(-staleMinimum)):
		add(ProblemStale, "The last good backup is dated %s, which is in the future. Is the clock of this computer right?", st.LastSuccess.Format("2 January 2006"))
	case now.Sub(st.LastSuccess) > max(3*interval, staleMinimum):
		add(ProblemStale, "The last good backup is %d days old.", int(now.Sub(st.LastSuccess)/(24*time.Hour)))
	}
	if st.Failures > 0 {
		add(ProblemLastFailed, "The last backup failed: %s", sentence(st.LastError))
	}
	for _, m := range s.Members {
		if m.Down != "" {
			add(ProblemDestinationDown, "Destination %q is not working: %s", m.Name, sentence(m.Down))
		}
	}
	for _, m := range s.Members {
		if m.Behind && m.Down == "" {
			add(ProblemDegraded, "Destination %q lacks data since %s. It is rebuilt by itself from the other destinations.",
				m.Name, st.Behind[m.Name].Local().Format("2 January"))
		}
	}
	for _, c := range s.Copies {
		if c.OnlyHere > 0 {
			add(ProblemCopyHasMore, "%s missing from the main backup, though nobody deleted them there on purpose. The copy %q still has them, and nothing is deleted from it until you decide.",
				plural(int64(c.OnlyHere), "backup is", "backups are"), c.Name)
		}
	}
	for _, c := range s.Copies {
		old := "has never been filled"
		if !c.Synced.IsZero() {
			old = fmt.Sprintf("is from %s", c.Synced.Local().Format("2 January"))
		}
		stale := !c.Current && !st.FirstSuccess.IsZero() && since(now, latest(c.Synced, st.FirstSuccess)) >= copyStale
		switch {
		case c.Damaged != "":
			add(ProblemCopyDamaged, "The copy %q has damage that could not be repaired, first: %s. Run a full check of the backup.", c.Name, c.Damaged)
		case c.Down != "" && !c.Away && !c.Current:
			add(ProblemCopyDown, "The copy %q could not be brought up to date: %s", c.Name, sentence(c.Down))
		case stale && c.Away:
			add(ProblemCopyStale, "The copy %q %s. Connect its drive to bring it up to date.", c.Name, old)
		case stale:
			add(ProblemCopyStale, "The copy %q %s.", c.Name, old)
		}
	}
	if since(now, st.FirstSuccess) >= unverifiedAfter(cfg) && since(now, st.LastVerified) >= unverifiedAfter(cfg) &&
		!st.FirstSuccess.IsZero() && st.CheckFailed == "" {
		add(ProblemUnverified, "No check of the stored data has succeeded for %d days.",
			int(unverifiedAfter(cfg)/(24*time.Hour)))
	}
	if b := st.LastBackup; b != nil && b.Partial() {
		add(ProblemPartial, "The last backup is incomplete: %s could not be read.", files(b.Stats.Errors))
	}
	if a.secrets.plain(cfg.SecretRef) {
		add(ProblemPlainSecrets, "No system keychain is used: storage passwords and this computer's key are in the file %s.", a.secrets.path)
	}
	for _, text := range a.almostFull(cfg, st.Stats) {
		add(ProblemAlmostFull, "%s", text)
	}
	if cfg.MonthlyBudgetUSD > 0 && st.Stats != nil {
		if cost, ok := a.currentCost(cfg, st.Stats); ok && cost > cfg.MonthlyBudgetUSD {
			add(ProblemOverBudget, "Storage costs about $%.2f a month, above your budget of $%.2f.", cost, cfg.MonthlyBudgetUSD)
		}
	}
	if cfg.PriceWatch && st.Stats != nil {
		if rep, err := a.costReport(cfg, st.Stats); err == nil && rep.SavingUSD > 0 {
			add(ProblemCheaper, "Another provider would be about $%.2f a month cheaper; see the cost report.", rep.SavingUSD)
		}
	}
	// Advice that somebody has decided to live with must not hide an emergency.
	s.Healthy = !slices.ContainsFunc(s.Codes, func(c string) bool {
		return !slices.Contains([]string{ProblemPlainSecrets, ProblemCheaper, ProblemOverBudget, ProblemCopyStale, ProblemAlmostFull}, c)
	})
	return s, nil
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// runningJob is the job running now, here or in another process.
func (a *App) runningJob() *Job {
	a.mu.Lock()
	cur := a.current
	a.mu.Unlock()
	if cur != nil {
		j := cur.snapshot()
		return &j
	}
	if !a.jobsLocked() {
		return nil
	}
	if h := a.history(); len(h) > 0 && h[0].State == JobRunning {
		return &h[0]
	}
	return nil
}
