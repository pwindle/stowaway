package main

import (
	"strings"
	"testing"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
	"stowaway/internal/tray"
)

// The icon stays calm over small things, and speaks up when backups do not happen.
func TestTrayIsCalm(t *testing.T) {
	for _, c := range []struct {
		codes []string
		hours int // since the last backup
		want  tray.Look
	}{
		{nil, 1, tray.OK},
		{[]string{app.ProblemPartial, app.ProblemPlainSecrets, app.ProblemCheaper, app.ProblemDegraded}, 1, tray.OK},
		{[]string{app.ProblemLastFailed, app.ProblemDestinationDown}, 5, tray.OK},
		{[]string{app.ProblemLastFailed}, 30, tray.Problem},
		{[]string{app.ProblemPartial, app.ProblemStale}, 72, tray.Problem},
		{[]string{app.ProblemVerifyFailed}, 1, tray.Problem},
		{[]string{app.ProblemVanished}, 1, tray.Problem},
	} {
		st := &app.Status{Configured: true, Codes: c.codes, LastBackup: &repo.Snapshot{Time: time.Now().Add(-time.Duration(c.hours) * time.Hour)}}
		for _, code := range c.codes {
			st.Problems = append(st.Problems, "text of "+code)
		}
		s := trayState(st)
		if s.Look != c.want || strings.Contains(s.Tip, "needs a look") != (c.want == tray.Problem) || strings.Contains(s.Tip, app.ProblemPartial) {
			t.Errorf("%v after %d hours: %+v", c.codes, c.hours, s)
		}
	}
}
