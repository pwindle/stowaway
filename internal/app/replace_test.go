package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"stowaway/internal/repo"
	"stowaway/internal/storage/spread"
)

// redundant is a backed up 2+1 set in root/a, b and c.
func redundant(t *testing.T) (a *App, root, src string, files map[string][]byte) {
	t.Helper()
	src, files = sources(t)
	root = t.TempDir()
	a = newApp(t, t.TempDir())
	setup(t, a, src, Redundancy{Data: 2, Parity: 1},
		local("a", filepath.Join(root, "a")), local("b", filepath.Join(root, "b")), local("c", filepath.Join(root, "c")))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	return a, root, src, files
}

func remove(t *testing.T, elem ...string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(elem...)); err != nil {
		t.Fatal(err)
	}
}

// survives checks that the backup can be restored without the named member.
func survives(t *testing.T, a *App, root, without string, files map[string][]byte) {
	t.Helper()
	dir := filepath.Join(root, without)
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	restored(t, newApp(t, a.Home()), files)
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
}

func TestBackupGoesOnWithoutOneDestinationAndHealsItself(t *testing.T) {
	a, root, src, files := redundant(t)
	clk := &fakeClock{t: time.Now()}
	a.clock = clk

	away := filepath.Join(root, "b")
	if err := os.Rename(away, away+".away"); err != nil {
		t.Fatal(err)
	}
	a.retire()
	files["new.txt"] = []byte("written while b was away")
	write(t, filepath.Join(src, "new.txt"), files["new.txt"])
	finished(t, a, JobDone)(a.StartBackup("user", false))
	s, err := a.Status(context.Background())
	if err != nil || !slices.Contains(s.Codes, ProblemDestinationDown) || slices.Contains(s.Codes, ProblemDegraded) {
		t.Fatal(s.Problems, err)
	}
	if m := s.Members[1]; m.Down == "" || !m.Behind || s.Members[0].Down != "" || s.Members[0].Behind {
		t.Fatalf("%+v", s.Members)
	}
	if strings.Contains(m1(s), `destination "b"`) || strings.Contains(m1(s), "local:") {
		t.Fatal(m1(s))
	}
	restored(t, a, files)

	tick := func() *Job {
		t.Helper()
		j, err := a.tick()
		if err != nil {
			t.Fatal(err)
		}
		if j != nil {
			j = finished(t, a, JobDone)(j, nil)
		}
		return j
	}
	// Not while it is away: healing and deleting could only fail.
	if j := tick(); j != nil {
		t.Fatal(j.Kind, j.Summary)
	}
	if err := os.Rename(away+".away", away); err != nil {
		t.Fatal(err)
	}
	clk.add(61 * time.Minute)
	a.sched.lastTick = clk.Now()
	if j := tick(); j == nil || j.Kind != JobBackup {
		t.Fatalf("%+v", j)
	}
	if s, _ := a.Status(context.Background()); !slices.Equal(s.Codes, []string{ProblemDegraded, ProblemPlainSecrets}) {
		t.Fatal(s.Codes, s.Problems)
	}
	if j := tick(); j == nil || j.Kind != JobHeal {
		t.Fatalf("%+v", j)
	}
	if s, _ := a.Status(context.Background()); s.Members[1] != (Member{Name: "b", Type: "local"}) {
		t.Fatalf("%+v", s.Members[1])
	}
	survives(t, a, root, "a", files)
	survives(t, a, root, "c", files)
}

func m1(s *Status) string { return s.Members[1].Down }

func TestReplaceDestination(t *testing.T) {
	for _, dead := range []bool{true, false} {
		a, root, src, files := redundant(t)
		if dead {
			remove(t, root, "b")
			a.retire()
			files["new.txt"] = []byte("written while b was away")
			write(t, filepath.Join(src, "new.txt"), files["new.txt"])
			finished(t, a, JobDone)(a.StartBackup("user", false))
		}
		before := objects(t, filepath.Join(root, "b"))
		j := finished(t, a, JobDone)(a.StartReplace("b", local("d", filepath.Join(root, "d"))))
		if !strings.Contains(j.Summary, `"d" now takes the place of "b"`) {
			t.Fatal(j.Summary)
		}
		if !slices.Equal(before, objects(t, filepath.Join(root, "b"))) {
			t.Fatal("the old place was changed")
		}
		s, _ := a.Status(context.Background())
		if !slices.Equal(s.Destinations, []string{"a", "d", "c"}) || !slices.Equal(s.Codes, []string{ProblemPlainSecrets}) {
			t.Fatal(s.Destinations, s.Problems)
		}
		survives(t, a, root, "a", files)
		survives(t, a, root, "c", files)
		survives(t, a, root, "d", files)
		finished(t, a, JobDone)(a.StartBackup("user", false))
		finished(t, a, JobDone)(a.StartPrune("user", false))

		// The credentials of before are deleted, but not at once.
		st := a.loadState()
		if len(st.OldSecrets) != 1 {
			t.Fatal(st.OldSecrets)
		}
		for ref := range st.OldSecrets {
			user := secretUser(ref, deviceName, deviceSecret)
			if _, err := a.secrets.Get(user); err != nil {
				t.Fatal(err)
			}
			a.dropOldSecrets(a.Config(), st, a.now().Add(keepOldSecrets/2))
			if _, err := a.secrets.Get(user); err != nil {
				t.Fatal(err)
			}
			a.dropOldSecrets(a.Config(), st, a.now().Add(2*keepOldSecrets))
			if _, err := a.secrets.Get(user); err == nil {
				t.Fatal("old secrets kept")
			}
		}
		finished(t, a, JobDone)(a.StartBackup("user", false))
	}
}

func TestReplaceRefusesUnsafePlaces(t *testing.T) {
	a, root, src, files := redundant(t)
	if _, err := a.StartReplace("b", local("d", filepath.Join(root, "a"))); err == nil {
		t.Fatal("two destinations in one place")
	}
	if _, err := a.StartReplace("x", local("d", filepath.Join(root, "d"))); err == nil {
		t.Fatal("unknown destination")
	}
	// The same folder by another name.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(root, "a"), link); err == nil {
		j := finished(t, a, JobFailed)(a.StartReplace("b", local("d", link)))
		if !strings.Contains(j.Error, "same place") {
			t.Fatal(j.Error)
		}
	}
	// Another backup.
	other := newApp(t, t.TempDir())
	setup(t, other, src, Redundancy{}, local("x", filepath.Join(root, "x")))
	before := objects(t, filepath.Join(root, "x"))
	j := finished(t, a, JobFailed)(a.StartReplace("b", local("d", filepath.Join(root, "x"))))
	if !strings.Contains(j.Error, "another backup") {
		t.Fatal(j.Error)
	}
	if !slices.Equal(before, objects(t, filepath.Join(root, "x"))) {
		t.Fatal("the other backup was changed")
	}
	if a.Config().Destinations[1].Name != "b" {
		t.Fatal("switched")
	}

	// An earlier attempt that did not finish, with data deleted since.
	old := filepath.Join(root, "d")
	if err := os.CopyFS(old, os.DirFS(filepath.Join(root, "b"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(old, "config")); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(old, "data", "aa", strings.Repeat("a", 64))
	write(t, stray, []byte("stray"))
	finished(t, a, JobDone)(a.StartReplace("b", local("b", old)))
	if _, err := os.Stat(stray); err == nil {
		t.Fatal("a deleted object came back")
	}
	survives(t, a, root, "a", files)
}

func TestHealMakesWayForBackups(t *testing.T) {
	a, root, _, _ := redundant(t)
	remove(t, root, "b")
	if err := os.Mkdir(filepath.Join(root, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	a.markBehind("b")
	a.scheduling.Store(true)
	cfg := a.Config()
	dests, _ := a.loadSecrets(cfg)
	st, err := a.buildStack(context.Background(), dests, cfg.Redundancy, stackOptions{fresh: anyDestination})
	if err != nil {
		t.Fatal(err)
	}
	defer st.backend.Close()
	r := &running{app: a}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.heal(ctx, r, cfg, st, false); err == nil {
		t.Fatal("cancelling is not making way")
	}
	long := healSlice
	healSlice = time.Nanosecond
	a.updateState(func(s *state) { s.LastSuccess = a.now().Add(-2 * time.Hour) }) // one is due
	err = a.heal(context.Background(), r, cfg, st, false)
	healSlice = long
	if err != nil || !strings.Contains(r.job.Summary, "goes on after the next backup") {
		t.Fatal(err, r.job.Summary)
	}
	if len(a.loadState().Behind) != 1 {
		t.Fatal("forgot what is missing")
	}
	if err := a.heal(context.Background(), r, cfg, st, false); err != nil || len(a.loadState().Behind) != 0 {
		t.Fatalf("%v %+v %+v", err, a.loadState().Behind, r.job)
	}
	rep, err := st.spread.Heal(context.Background(), spread.HealOptions{DryRun: true})
	if err != nil || rep.Repaired != 0 {
		t.Fatal(rep, err)
	}
}

func TestSuspiciousChange(t *testing.T) {
	stats := func(files, isNew, changed int64) *repo.Snapshot {
		return &repo.Snapshot{ID: "x", Parent: "p", Stats: repo.SnapshotStats{Files: files, FilesNew: isNew, FilesChanged: changed}}
	}
	for _, c := range []struct {
		prev, cur *repo.Snapshot
		want      bool
	}{
		{stats(1000, 0, 0), stats(1000, 0, 400), false},
		{stats(1000, 0, 0), stats(1000, 0, 600), true},   // encrypted in place
		{stats(1000, 0, 0), stats(1001, 901, 0), true},   // encrypted under new names
		{stats(1000, 0, 0), stats(5000, 4000, 0), false}, // a lot of new photos
		{stats(1000, 0, 0), stats(300, 0, 0), true},      // a folder is gone
		{stats(30, 0, 0), stats(30, 0, 30), false},       // too few to tell
		{stats(30, 0, 0), stats(0, 0, 0), true},
		{stats(0, 0, 0), stats(100, 100, 0), false},
	} {
		if got := suspicious(c.prev, c.cur) != nil; got != c.want {
			t.Errorf("%+v then %+v: %v", c.prev.Stats, c.cur.Stats, got)
		}
	}
	first := stats(300, 0, 0)
	first.Sources = []string{"/other"}
	if suspicious(stats(1000, 0, 0), first) != nil {
		t.Error("other folders were chosen")
	}

	src, _ := sources(t)
	for i := range 60 {
		write(t, filepath.Join(src, "many", strconv.Itoa(i)+".txt"), []byte{byte(i)})
	}
	a := newApp(t, t.TempDir())
	setup(t, a, src, Redundancy{}, local("disk", filepath.Join(t.TempDir(), "disk")))
	good := finished(t, a, JobDone)(a.StartBackup("user", false))
	remove(t, src, "many")
	bad := finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartBackup("user", false)) // does not make it look normal
	s, _ := a.Status(context.Background())
	if s.Alarm == nil || *s.Alarm != (Alarm{Snapshot: bad.SnapshotID, Before: good.SnapshotID}) || !slices.Contains(s.Codes, ProblemSuspicious) {
		t.Fatal(s.Alarm, s.Problems)
	}
	if !strings.Contains(strings.Join(s.Problems, "\n"), "Of 62 files, 60 vanished at once") {
		t.Fatal(s.Problems)
	}
	if _, err := a.StartPrune("user", false); err == nil {
		t.Fatal("pruned in spite of the alarm")
	}
	finished(t, a, JobDone)(a.StartPrune("user", true))
	st := a.loadState()
	if kind := dueJob(a.Config(), st, a.now().Add(time.Minute)); kind != "" {
		t.Fatal(kind)
	}
	if err := a.DismissAlarm(); err != nil {
		t.Fatal(err)
	}
	if kind := dueJob(a.Config(), a.loadState(), a.now().Add(time.Minute)); kind != JobPrune {
		t.Fatal(kind)
	}
}

func TestUnverified(t *testing.T) {
	a := newApp(t, t.TempDir())
	a.secrets.ring = &fakeRing{}
	configure(t, a, nil)
	now := a.now()
	for days, want := range map[int]bool{5: false, 30: true} {
		a.updateState(func(s *state) {
			*s = state{FirstSuccess: now.Add(-90 * 24 * time.Hour), LastSuccess: now, LastVerified: now.Add(-time.Duration(days) * 24 * time.Hour)}
		})
		s, _ := a.Status(context.Background())
		if slices.Contains(s.Codes, ProblemUnverified) != want {
			t.Error(days, s.Problems)
		}
	}
}

func TestNotifications(t *testing.T) {
	now := time.Now()
	hour := func(n int) time.Time { return now.Add(time.Duration(n) * time.Hour) }
	codes := []string{ProblemLastFailed, ProblemVerifyFailed, ProblemCheaper}
	due, known := dueNotices(nil, codes, now)
	if !slices.Equal(due, []string{ProblemVerifyFailed}) || len(known) != 2 {
		t.Fatal(due, known)
	}
	known[ProblemVerifyFailed] = notice{Since: now, Told: now}
	if due, _ = dueNotices(known, codes, hour(1)); len(due) != 0 {
		t.Fatal("told again", due)
	}
	if due, _ = dueNotices(known, codes, hour(25)); !slices.Equal(due, []string{ProblemLastFailed}) {
		t.Fatal(due)
	}
	if due, _ = dueNotices(known, codes, hour(24*8)); len(due) != 2 {
		t.Fatal("no reminder", due)
	}
	if _, known = dueNotices(known, nil, hour(2)); len(known) != 0 {
		t.Fatal("remembers a solved problem", known)
	}

	var got []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Header.Get("Title")+"|"+string(b))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	a := newApp(t, t.TempDir())
	var shown []string
	a.desktop = func(_ context.Context, title, text string) error { shown = append(shown, text); return nil }
	configure(t, a, func(c *Config) { c.Notify = Notify{Desktop: true, URL: srv.URL + "/topic"} })
	a.updateState(func(s *state) {
		s.LastSuccess, s.CheckFailed = now, `C:\private\path is damaged`
	})
	a.report(context.Background())
	a.report(context.Background())
	if len(got) != 1 || len(shown) != 1 || !strings.Contains(shown[0], "private") {
		t.Fatal(got, shown)
	}
	if strings.Contains(got[0], "private") || !strings.HasPrefix(got[0], "Your backup needs attention|A check found damage in the backup.") {
		t.Fatal(got)
	}
	status = http.StatusForbidden
	secret := Notify{URL: srv.URL + "/secret-topic"}
	if err := a.TestNotify(context.Background(), secret); err == nil || strings.Contains(err.Error(), "secret-topic") {
		t.Fatal(err)
	}
	srv.Close()
	if err := a.TestNotify(context.Background(), secret); err == nil || strings.Contains(err.Error(), "secret-topic") {
		t.Fatal(err)
	}
	if err := a.TestNotify(context.Background(), Notify{URL: "file:///etc/passwd"}); err == nil {
		t.Fatal("accepted")
	}
}

func TestStartOver(t *testing.T) {
	src, files := sources(t)
	root := t.TempDir()
	a := newApp(t, t.TempDir())
	first := setup(t, a, src, Redundancy{}, local("one", filepath.Join(root, "one")))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	before := objects(t, filepath.Join(root, "one"))
	req := SetupRequest{Destinations: []DestinationInput{local("two", filepath.Join(root, "two"))}, Passphrase: passphrase, Sources: []string{src}}
	if _, err := a.Setup(context.Background(), req); err == nil {
		t.Fatal("replaced without asking")
	}
	req.Replace = true
	second, err := a.Setup(context.Background(), req)
	if err != nil || second.RepoID == first.RepoID {
		t.Fatal(second, err)
	}
	if s, _ := a.Status(context.Background()); !slices.Contains(s.Codes, ProblemNeverBackedUp) || s.LastBackup != nil {
		t.Fatal(s.Problems)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	restored(t, a, files)
	if !slices.Equal(before, objects(t, filepath.Join(root, "one"))) {
		t.Fatal("the old backup was changed")
	}

	// One place for two copies is no redundancy.
	req.Destinations = []DestinationInput{local("x", filepath.Join(root, "x")), local("y", filepath.Join(root, "x"))}
	req.Redundancy = Redundancy{Data: 1, Parity: 1}
	if _, err := a.Setup(context.Background(), req); err == nil || !strings.Contains(err.Error(), "same place") {
		t.Fatal(err)
	}
	if a.Config().RepoID != second.RepoID {
		t.Fatal("a failed setup changed the configuration")
	}
}
