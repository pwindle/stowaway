package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/server"
	"stowaway/internal/update"
)

func TestUpdateWaits(t *testing.T) {
	how, idle, watched := app.UpdatesAuto, true, false
	u := newUpdater(filepath.Join(t.TempDir(), "home"))
	u.mode, u.idle, u.watched = func() string { return how }, func() bool { return idle }, func() bool { return watched }
	u.can, u.found, u.since = true, &update.Release{Version: "9.0.0"}, time.Now()
	check := func(what string, due bool, waiting string) {
		t.Helper()
		if got := u.due(how, watched); got != due {
			t.Errorf("%s: due %v", what, got)
		}
		if got := u.Updates().Waiting; got != waiting {
			t.Errorf("%s: waiting %q, not %q", what, got, waiting)
		}
	}
	check("nothing in the way", true, "")
	idle = false
	check("a job", true, "job")
	idle, watched = true, true
	check("the page", false, "page")
	u.since = time.Now().Add(-waitForPage - time.Minute)
	check("the page for a day", true, "")
	u.since, watched = time.Now(), false
	u.ask(true)
	check("the question is open", false, "later")
	u.putOff()
	u.ask(false)
	check("not now", false, "later")
	u.after = time.Time{}
	how = app.UpdatesNotify
	check("only tell", false, "")
	how, u.st.Failed = app.UpdatesAuto, "9.0.0"
	check("failed before", false, "")
	u.wanted, u.busy, watched, idle = true, "waiting", true, false
	check("asked for, with a job", true, "job")
	idle = true
	check("asked for, with the page open", true, "")
}

func TestUpdateWords(t *testing.T) {
	s := server.UpdateStatus{Version: "1.0.0", Available: "2.0.0", Notes: "Better."}
	for _, c := range []struct {
		auto, job, open bool
		want            string
	}{
		{true, false, false, "by itself in about a day"},
		{false, false, false, "later from this icon"},
		{true, true, true, "a job is running"},
		{true, false, true, "opens its page again"},
	} {
		if q := updateQuestion(s, c.auto, c.job, c.open); !strings.Contains(q, c.want) || !strings.Contains(q, "Better.") {
			t.Errorf("%+v: %s", c, q)
		}
	}
	for _, w := range []string{"page", "job", "later"} {
		if s.Waiting = w; waitingLine(s) == "" {
			t.Error("no words for", w)
		}
	}
}

func TestAnnouncementOnce(t *testing.T) {
	home := t.TempDir()
	u := newUpdater(home)
	u.st.Announce = "Done."
	u.save()
	if next := newUpdater(home); next.announcement() != "Done." || next.announcement() != "" || newUpdater(home).announcement() != "" {
		t.Error("not told exactly once")
	}
}
