package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
	"stowaway/internal/tray"
)

// showTray keeps the icon next to the clock up to date until ctx ends.
func showTray(ctx context.Context, a *app.App, u *updater, login func() string, quit func(), logf func(string, ...any)) {
	if os.Getenv("STOWAWAY_TRAY") == "off" {
		return
	}
	states := make(chan tray.State)
	events, unsubscribe := a.Subscribe()
	go func() {
		defer unsubscribe()
		var last tray.State
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			if st, err := a.Status(ctx); err == nil {
				if s := trayState(st); s != last {
					select {
					case states <- s:
						last = s
					case <-ctx.Done():
						return
					}
				}
			}
			// Events come in bursts, and each look reads files.
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
			for more := true; more; {
				select {
				case <-events:
				default:
					more = false
				}
			}
			select {
			case <-events:
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	do := func(what string, fn func() error) func() {
		return func() {
			if err := fn(); err != nil {
				tray.Tell("Stowaway", what+" did not work: "+err.Error())
			}
		}
	}
	menu := func() []tray.Item {
		items := []tray.Item{{Text: "Open Stowaway", Main: true, Do: do("Opening the page", func() error { return openBrowser(login()) })}}
		st, err := a.Status(ctx)
		if err == nil && st.Configured {
			items = append(items, tray.Item{Text: trayLine(st)}, tray.Item{})
			if j := st.Running; j != nil {
				items = append(items, tray.Item{Text: "Stop what is running", Do: do("Stopping", func() error { return a.Cancel(j.ID) })})
			} else {
				items = append(items, tray.Item{Text: "Back up now", Do: do("Starting a backup", func() error { _, err := a.StartBackup("manual", false); return err })})
			}
			if st.Paused {
				items = append(items, tray.Item{Text: "Resume scheduled backups", Do: do("Resuming", func() error { return a.SetPaused(false) })})
			} else {
				items = append(items, tray.Item{Text: "Pause scheduled backups", Do: do("Pausing", func() error { return a.SetPaused(true) })})
			}
		}
		if s := u.Updates(); s.Source {
			items = append(items, tray.Item{})
			switch {
			case s.Busy != "":
				items = append(items, tray.Item{Text: "Updating to version " + s.Available + "…"})
			case s.Available != "" && s.CanInstall:
				items = append(items, tray.Item{Text: "Update to version " + s.Available, Do: do("Updating", func() error { return u.InstallUpdate(false) })})
			default:
				items = append(items, tray.Item{Text: "Check for updates", Do: do("Looking for updates", func() error {
					if err := u.CheckUpdates(ctx); err != nil {
						return err
					}
					if s := u.Updates(); s.Available == "" {
						tray.Tell("Stowaway", "You have the newest version, "+repo.Version+".")
					} else {
						tray.Tell("Stowaway", "Version "+s.Available+" is available.")
					}
					return nil
				})})
			}
		}
		return append(items, tray.Item{}, tray.Item{Text: "Quit Stowaway", Do: func() {
			text := "Nothing is backed up until you open Stowaway again."
			if st, err := a.Status(ctx); err == nil && st.Running != nil {
				text = "A job is running. It will be stopped, and what is done so far is kept.\n\n" + text
			}
			if tray.Ask("Quit Stowaway?", text) {
				quit()
			}
		}})
	}
	if err := tray.Run(ctx, tray.Options{States: states, Menu: menu}); err != nil {
		logf("no icon in the taskbar: %v", err)
	}
}

func trayState(st *app.Status) tray.State {
	s := tray.State{Tip: "Stowaway: " + trayLine(st)}
	switch {
	case !st.Configured:
		s.Tip = "Stowaway: not set up yet"
	case st.Running != nil:
		s.Look = tray.Busy
	case trayProblem(st) != "":
		s.Look = tray.Problem
	case st.Paused:
		s.Look = tray.Paused
	}
	return s
}

// trayProblem is the first problem worth changing the icon for, or "". The page
// lists the others: small things such as a file that was locked, things that
// Stowaway repairs by itself, and failures of the last hours, as a computer is
// often offline for a while.
func trayProblem(st *app.Status) string {
	recent := st.LastBackup != nil && time.Since(st.LastBackup.Time) < 24*time.Hour
	for i, text := range st.Problems {
		if i >= len(st.Codes) {
			return text
		}
		switch st.Codes[i] {
		case app.ProblemPartial, app.ProblemPlainSecrets, app.ProblemCheaper, app.ProblemDegraded:
		case app.ProblemLastFailed, app.ProblemDestinationDown:
			if !recent {
				return text
			}
		default:
			return text
		}
	}
	return ""
}

// trayLine is the state in a few words.
func trayLine(st *app.Status) string {
	switch {
	case st.Running != nil:
		what := map[string]string{app.JobBackup: "Backing up", app.JobRestore: "Restoring", app.JobCheck: "Checking the backup"}[st.Running.Kind]
		if what == "" {
			what = "Working"
		}
		if p := st.Running.Progress; p.BytesTotal > 0 && p.BytesDone > 0 {
			what += fmt.Sprintf(", %d%%", min(99, 100*p.BytesDone/p.BytesTotal))
		}
		return what
	case trayProblem(st) != "" && st.LastBackup == nil:
		return trayProblem(st)
	case trayProblem(st) != "":
		return "needs a look. " + trayProblem(st)
	case st.Paused:
		return "Scheduled backups are paused"
	case st.LastBackup == nil:
		return "No backup yet"
	}
	at := st.LastBackup.Time.Local()
	when := at.Format("2 January 15:04")
	if now := time.Now(); at.Format(time.DateOnly) == now.Format(time.DateOnly) {
		when = "today " + at.Format("15:04")
	} else if at.Format(time.DateOnly) == now.AddDate(0, 0, -1).Format(time.DateOnly) {
		when = "yesterday " + at.Format("15:04")
	}
	return "Last backup " + when
}
