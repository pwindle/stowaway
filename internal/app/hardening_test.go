package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"stowaway/internal/repo"
)

func status(t *testing.T, a *App) *Status {
	t.Helper()
	s, err := a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func snapshotIDs(t *testing.T, a *App) (ids []string) {
	t.Helper()
	r, err := a.Repo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := r.Snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snaps {
		ids = append(ids, s.ID)
	}
	return ids
}

func TestAlarmLooksCloser(t *testing.T) {
	t.Parallel()
	docs, all := repo.SourceStat{Path: "/docs", Files: 40}, repo.SourceStat{Path: "/all", Files: 9000}
	snap := func(edit func(s *repo.Snapshot)) *repo.Snapshot {
		s := &repo.Snapshot{ID: "x", Parent: "p", Sources: []string{"/all", "/docs"}}
		s.Stats = repo.SnapshotStats{Files: 9040, Personal: 1000, Sources: []repo.SourceStat{all, docs}}
		if edit != nil {
			edit(s)
		}
		return s
	}
	for name, c := range map[string]struct {
		edit func(s *repo.Snapshot)
		text string // "" means no alarm
	}{
		"nothing": {nil, ""},
		"a folder is empty": {func(s *repo.Snapshot) {
			s.Stats.Files, s.Stats.Sources = 9000, []repo.SourceStat{all, {Path: "/docs"}}
		}, "Of 40 files in /docs, 40 vanished"},
		"a folder is empty, and an exclusion is new": {func(s *repo.Snapshot) {
			s.Excludes = []string{"*.iso"}
			s.Stats.Files, s.Stats.Sources = 9000, []repo.SourceStat{all, {Path: "/docs"}}
		}, "Of 40 files in /docs, 40 vanished"},
		"an exclusion takes most of a folder": {func(s *repo.Snapshot) {
			s.Excludes = []string{"*.iso"}
			s.Stats.Files, s.Stats.Sources = 140, []repo.SourceStat{{Path: "/all", Files: 100}, docs}
		}, ""},
		"a folder is gone from the list": {func(s *repo.Snapshot) {
			s.Sources, s.Stats.Files, s.Stats.Sources = []string{"/all"}, 9000, []repo.SourceStat{all}
		}, ""},
		"documents get encrypted": {func(s *repo.Snapshot) {
			s.Stats.FilesChanged, s.Stats.PersonalChanged = 400, 400
		}, "Of 1,000 documents, photos and the like, 400 changed"},
		"documents get other names": {func(s *repo.Snapshot) {
			s.Stats.FilesNew, s.Stats.Personal = 400, 600
		}, "Of 1,000 documents, photos and the like, 400 vanished"},
		"a day of work": {func(s *repo.Snapshot) {
			s.Stats.FilesChanged, s.Stats.PersonalChanged = 900, 90
		}, ""},
		"rot": {func(s *repo.Snapshot) {
			s.Stats.Silent, s.Silent = 1, []string{"/docs/a.jpg"}
		}, "1 document or photo has changed although nothing wrote to them, so the disk may be failing (first: /docs/a.jpg)"},
	} {
		al := suspicious(snap(nil), snap(c.edit))
		if (al != nil) != (c.text != "") || al != nil && !strings.HasPrefix(al.text(), c.text) {
			t.Errorf("%s: %+v", name, al)
			if al != nil {
				t.Log(al.text())
			}
		}
	}
}

// Whatever this computer has forgotten, the backup before the disaster is still there.
func TestAlarmWithoutMemory(t *testing.T) {
	t.Parallel()
	src, _ := sources(t)
	for i := range 60 {
		write(t, filepath.Join(src, "many", strconv.Itoa(i)+".txt"), []byte{byte(i)})
	}
	a := newApp(t, t.TempDir())
	setup(t, a, src, Redundancy{}, local("disk", filepath.Join(t.TempDir(), "disk")))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	for _, name := range []string{stateFile, stateFile + ".bak"} {
		if err := os.Remove(filepath.Join(a.home, name)); err != nil {
			t.Fatal(err)
		}
	}
	remove(t, src, "many")
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if s := status(t, a); s.Alarm == nil {
		t.Error("no alarm:", s.Problems)
	}
}

func TestDamagedState(t *testing.T) {
	t.Parallel()
	a := newApp(t, t.TempDir())
	src, _ := sources(t)
	setup(t, a, src, Redundancy{}, local("disk", filepath.Join(t.TempDir(), "disk")))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	a.updateState(func(s *state) { s.Alarm, s.Paused = &alarm{Files: 5, Gone: 5}, true })
	a.updateState(func(s *state) {})
	path := filepath.Join(a.home, stateFile)
	write(t, path, []byte(`{"paused": tr`))
	if st := a.loadState(); st.Alarm == nil || !st.Paused || st.LastBackup == nil {
		t.Errorf("the previous version was not used: %+v", st)
	}
	a.updateState(func(s *state) { s.Failures = 0 })
	if st := a.loadState(); st.Alarm == nil || !st.Paused {
		t.Errorf("the previous version was not kept: %+v", st)
	}

	for _, p := range []string{path, path + ".bak"} {
		write(t, p, make([]byte, 100)) // as after a power failure
	}
	a.updateState(func(s *state) { s.Failures = 0 })
	s := status(t, a)
	if !slices.Contains(s.Codes, ProblemSuspicious) || !strings.Contains(strings.Join(s.Problems, " "), "cannot tell whether something was wrong") {
		t.Fatal(s.Problems)
	}
	if _, err := a.StartPrune("user", false); err == nil {
		t.Error("deletes old backups without knowing whether all is well")
	}
	if err := a.DismissAlarm(); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartPrune("user", false))
}

func TestHistoryOfOtherComputers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newApp(t, t.TempDir())
	src, _ := sources(t)
	setup(t, a, src, Redundancy{}, local("disk", filepath.Join(t.TempDir(), "disk")))
	r, err := a.Repo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := r.Backup(ctx, repo.BackupOptions{Sources: []string{src}, Host: "another computer"}); err != nil {
			t.Fatal(err)
		}
		finished(t, a, JobDone)(a.StartBackup("user", false))
	}
	c := a.Config()
	c.Retention = repo.Policy{Last: 1}
	if err := a.UpdateConfig(c); err != nil {
		t.Fatal(err)
	}
	p, err := a.PreviewRetention(ctx, repo.Policy{Last: 1})
	if err != nil || p.Keep != 1 || p.Remove != 2 || p.Others != 3 || p.UndoDays != c.TrashDays {
		t.Errorf("%+v %v", p, err)
	}
	finished(t, a, JobDone)(a.StartPrune("user", false))
	if n := len(snapshotIDs(t, a)); n != 4 {
		t.Errorf("%d backups are left", n)
	}

	// Two minds changed.
	gone, err := a.RemovedSnapshots(ctx)
	if err != nil || len(gone) != 2 {
		t.Fatal(gone, err)
	}
	if err := a.RestoreRemoved(ctx, []string{gone[1].Snapshot.ID}); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartPrune("user", false))
	ids := snapshotIDs(t, a)
	if len(ids) != 5 || !slices.Contains(ids, gone[1].Snapshot.ID) {
		t.Errorf("%d backups are left", len(ids))
	}
	if err := a.Pin(ctx, gone[1].Snapshot.ID, false); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartPrune("user", false))
	if n := len(snapshotIDs(t, a)); n != 4 {
		t.Errorf("%d backups are left", n)
	}
}

// Somebody deletes backups at the provider, and even their data.
func TestVanishedBackups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, clk, src, mainDir, copyDir, want := withCopy(t)
	first := finished(t, a, JobDone)(a.StartBackup("user", false)).SnapshotID
	finished(t, a, JobDone)(a.StartCopy("", false))
	before := packs(t, mainDir)
	write(t, filepath.Join(src, "new.txt"), []byte("new"))
	last := finished(t, a, JobDone)(a.StartBackup("user", false)).SnapshotID
	snapshotIDs(t, a)

	remove(t, mainDir, "snapshots", first)
	if ids := snapshotIDs(t, a); len(ids) != 2 {
		t.Fatal("it was not put back")
	}
	s := status(t, a)
	if !slices.Contains(s.Codes, ProblemVanished) || !strings.Contains(strings.Join(s.Problems, " "), "put everything back") || s.Healthy {
		t.Fatal(s.Problems)
	}
	if _, err := a.StartPrune("user", false); err == nil {
		t.Error("deletes more although somebody is at it")
	}
	if err := a.DismissVanished(); err != nil {
		t.Fatal(err)
	}
	if s := status(t, a); slices.Contains(s.Codes, ProblemVanished) {
		t.Error(s.Problems)
	}

	remove(t, mainDir, "snapshots", first)
	for _, p := range before {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if ids := snapshotIDs(t, a); len(ids) != 1 || ids[0] != last {
		t.Fatal(ids)
	}
	if err := a.DismissVanished(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		clk.add(40 * day)
		finished(t, a, JobDone)(a.StartCopy("", false))
	}
	if s := status(t, a); !slices.Contains(s.Codes, ProblemCopyHasMore) || s.Copies[0].OnlyHere != 1 {
		t.Fatalf("%v %+v", s.Problems, s.Copies)
	}
	finished(t, a, JobDone)(a.StartAdopt("usb"))
	if ids := snapshotIDs(t, a); len(ids) != 2 {
		t.Fatal(ids)
	}
	target := t.TempDir()
	finished(t, a, JobDone)(a.StartRestore(repo.RestoreOptions{SnapshotID: first, Target: target}))
	checkRestored(t, target, src, want)
	finished(t, a, JobDone)(a.StartCopy("", false))
	if s := status(t, a); slices.Contains(s.Codes, ProblemCopyHasMore) {
		t.Error(s.Problems)
	}

	// Now they are to go.
	remove(t, mainDir, "snapshots", first)
	os.RemoveAll(filepath.Join(a.home, "cache"))
	finished(t, a, JobDone)(a.StartCopy("", false))
	a.DismissVanished()
	if s := status(t, a); s.Copies[0].OnlyHere == 1 {
		if err := a.LetGo(ctx, "usb"); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		clk.add(40 * day)
		finished(t, a, JobDone)(a.StartCopy("", false))
	}
	if s := status(t, a); s.Copies[0].OnlyHere != 0 {
		t.Errorf("%+v", s.Copies)
	}
	if _, err := os.Stat(filepath.Join(copyDir, "snapshots", first)); len(snapshotIDs(t, a)) == 1 && err == nil {
		t.Error("the copy keeps it forever")
	}
}

// The same folder has more than one name.
func TestSamePlaceTwice(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("uses that Windows ignores the case")
	}
	ctx := context.Background()
	a, _, _, mainDir, copyDir, _ := withCopy(t)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartCopy("", false))
	for _, dir := range []string{mainDir, copyDir} {
		other := strings.ToUpper(dir)
		if err := a.AddCopy(ctx, local("again", other)); err == nil {
			t.Error("a second copy went to the place of another:", other)
		}
		if j, err := a.StartMove([]DestinationInput{local("again", other)}, Redundancy{}); err == nil {
			finished(t, a, JobFailed)(j, err)
		}
	}
	if got := a.Config().Destinations[0].Params["path"]; got != mainDir {
		t.Error("the backup is now in", got)
	}
}

// Taking a folder out of the old backups must neither look like an attack nor
// hide one.
func TestStripAndTheAlarm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newApp(t, t.TempDir())
	src := t.TempDir()
	put := func(dir string, n int, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(src, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if err := os.WriteFile(filepath.Join(src, dir, strconv.Itoa(i)+".docx"), []byte(text+dir+strconv.Itoa(i)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("old", 300, "")
	put("docs", 100, "")
	setup(t, a, src, Redundancy{}, local("disk", filepath.Join(t.TempDir(), "disk")))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartBackup("user", false))

	pattern := filepath.Join(src, "old") + string(filepath.Separator)
	if _, err := a.StartStrip(nil); err == nil {
		t.Error("nothing was named, and nobody minds")
	}
	if _, err := a.StartStrip([]string{"!*.docx"}); err == nil {
		t.Error("a bad pattern is accepted")
	}
	p, err := a.PreviewStrip(ctx, []string{pattern})
	if err != nil || p.Snapshots != 2 || p.Files != 300 || p.Bytes == 0 || p.UndoDays != a.Config().TrashDays {
		t.Fatalf("%+v %v", p, err)
	}
	c := a.Config()
	c.AppendOnly = true
	if err := a.UpdateConfig(c); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartStrip([]string{pattern}); err == nil {
		t.Error("a computer that never deletes changed old backups")
	}
	c.AppendOnly = false
	c.Excludes = append([]string{pattern}, c.Excludes...)
	if err := a.UpdateConfig(c); err != nil {
		t.Fatal(err)
	}
	j := finished(t, a, JobDone)(a.StartStrip([]string{pattern}))
	if !strings.Contains(j.Summary, "300 files out of 2 old backups") {
		t.Error(j.Summary)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if s := status(t, a); s.Alarm != nil || slices.Contains(s.Codes, ProblemVanished) {
		t.Fatalf("%+v %v", s.Alarm, s.Problems)
	}
	ids := snapshotIDs(t, a)

	// Now the real thing: everything left gets encrypted.
	put("docs", 100, "encrypted ")
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if s := status(t, a); s.Alarm == nil {
		t.Fatal("no alarm")
	}
	if _, err := a.StartStrip([]string{"*.docx"}); err == nil {
		t.Error("old backups can be changed while the alarm is on")
	}
	if _, err := a.PreviewStrip(ctx, []string{"*.docx"}); err == nil {
		t.Error("and a preview says nothing about it")
	}
	if n := len(snapshotIDs(t, a)); n != len(ids)+1 {
		t.Errorf("%d backups", n)
	}
}

func TestUsageHasPrices(t *testing.T) {
	t.Parallel()
	a := newApp(t, t.TempDir())
	u := a.priceUsage(&repo.Usage{Bytes: 2e12, Groups: []repo.GroupUsage{
		{ExcludeGroup: repo.ExcludeGroup{ID: "games"}, Bytes: 1e12}, {ExcludeGroup: repo.ExcludeGroup{ID: "system"}, Bytes: 5e11, LeftOut: true}},
		Suggestions: []repo.Suggestion{{Pattern: "group:games:/x/", Bytes: 1e12}}})
	if u.MonthlyUSD <= 0 || u.SavingUSD["games"] <= 0 || u.SavingUSD["games"] >= u.MonthlyUSD || u.SavingUSD["system"] <= 0 || u.SavingUSD["group:games:/x/"] != u.SavingUSD["games"] {
		t.Errorf("%.2f %v", u.MonthlyUSD, u.SavingUSD)
	}
}
