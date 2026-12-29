package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
	"stowaway/internal/server"
	"stowaway/internal/tray"
	"stowaway/internal/window"
)

// showTray keeps the icon next to the clock up to date until ctx ends.
func showTray(ctx context.Context, a *app.App, u *updater, login func() string, quit func(), logf func(string, ...any)) {
	if os.Getenv("STOWAWAY_TRAY") == "off" {
		return
	}
	if text := u.announcement(); text != "" {
		go tray.Tell("Stowaway", text)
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
		items := []tray.Item{{Text: "Open Stowaway", Main: true, Do: do("Opening the page", func() error {
			if openWindow(u.dir(), a.Home()) {
				return nil
			}
			return openBrowser(login())
		})}}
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
				items = append(items, tray.Item{Text: updatingLine(s)})
			case s.Available != "" && s.CanInstall:
				items = append(items, tray.Item{Text: "Update to version " + s.Available, Do: do("Updating", func() error {
					if err := u.installFromIcon(); err != nil {
						return err
					}
					if u.Updates().Waiting == "job" {
						tray.Tell("Stowaway", "A job is running. The update starts as soon as it is done.")
					}
					return nil
				})})
				if text := waitingLine(s); text != "" {
					items = append(items, tray.Item{Text: text})
				}
			default:
				items = append(items, tray.Item{Text: "Check for updates", Do: do("Looking for updates", func() error {
					u.ask(true)
					defer u.ask(false)
					if err := u.CheckUpdates(ctx); err != nil {
						return err
					}
					s := u.Updates()
					switch {
					case s.Available == "":
						tray.Tell("Stowaway", "You have the newest version, "+repo.Version+".")
					case !s.CanInstall:
						tray.Tell("Stowaway", "Version "+s.Available+" is available. This copy was not put here by the installer, so it cannot replace itself. Download the new version from where you got this one.")
					case tray.Ask("Update Stowaway?", updateQuestion(s, u.mode() == app.UpdatesAuto && s.Failed != s.Available, !u.idle(), u.open()), "Update now", "Not now"):
						return u.installFromIcon()
					default:
						u.putOff()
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
			if tray.Ask("Quit Stowaway?", text, "Quit", "Cancel") {
				window.Close(a.Home())
				quit()
			}
		}})
	}
	if err := tray.Run(ctx, tray.Options{States: states, Menu: menu}); err != nil {
		logf("no icon in the taskbar: %v", err)
	}
}

// updateQuestion says what happens with either answer.
func updateQuestion(s server.UpdateStatus, auto, job, open bool) string {
	text := "Version " + s.Available + " is available. You have version " + s.Version + "."
	if s.Failed == s.Available {
		text += " It did not work on this computer before, and the previous version was put back."
	}
	if s.Notes != "" {
		text += "\n\n" + s.Notes
	}
	switch {
	case job:
		text += "\n\nUpdate now: a job is running, so the update starts as soon as it is done."
	case open:
		text += "\n\nUpdate now: Stowaway closes for a moment and then opens its page again."
	default:
		text += "\n\nUpdate now: Stowaway closes for a moment and then tells you that it is done."
	}
	if auto {
		return text + "\n\nNot now: it installs by itself in about a day, while no job is running."
	}
	return text + "\n\nNot now: you can update later from this icon."
}

// updatingLine is the line of the menu for an update that was asked for.
func updatingLine(s server.UpdateStatus) string {
	if s.Waiting == "job" {
		return "Version " + s.Available + " installs when the job is done"
	}
	return "Updating to version " + s.Available + "…"
}

// waitingLine says why a version that installs by itself has not done so yet.
func waitingLine(s server.UpdateStatus) string {
	switch s.Waiting {
	case "page":
		return "It installs by itself after you close the Stowaway page"
	case "job":
		return "It installs by itself when the job is done"
	case "later":
		return "It installs by itself later"
	}
	return ""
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
	case st.RestoreOnly:
		return "Ready to get files back"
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
