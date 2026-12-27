package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

func TestConfig(t *testing.T) {
	home := t.TempDir()
	a := newApp(t, home)
	if a.Configured() {
		t.Fatal("configured before setup")
	}
	if err := a.UpdateConfig(a.Config()); !errors.Is(err, ErrNotConfigured) {
		t.Fatal(err)
	}
	configure(t, a, nil)

	c := a.Config()
	c.TrashDays, c.VerifyDays, c.PriceWatch = 14, 0, false
	c.Retention = repo.Policy{}
	c.Destinations, c.RepoID = nil, "changed" // must be ignored
	if err := a.UpdateConfig(c); err != nil {
		t.Fatal(err)
	}
	got := newApp(t, home).Config()
	if got.TrashDays != 14 || got.VerifyDays != 0 || got.PriceWatch || !got.Retention.IsZero() ||
		got.RepoID != "repo" || len(got.Destinations) != 1 {
		t.Fatalf("%+v", got)
	}
	bak, err := os.ReadFile(filepath.Join(home, "config.json.bak"))
	if err != nil || !strings.Contains(string(bak), `"trash_days": 7`) {
		t.Fatal("no backup of the previous version", err)
	}

	for name, edit := range map[string]func(*Config){
		"relative source": func(c *Config) { c.Sources = []string{"docs"} },
		"schedule":        func(c *Config) { c.Schedule = Schedule{Mode: ScheduleDaily, At: "25:00"} },
		"trash":           func(c *Config) { c.TrashDays = 0 },
	} {
		bad := a.Config()
		edit(&bad)
		if a.UpdateConfig(bad) == nil {
			t.Error(name, "accepted")
		}
	}
	two := a.Config()
	two.Redundancy = Redundancy{Data: 1, Parity: 1}
	if two.validate() == nil {
		t.Error("layout must match the destinations")
	}

	path := filepath.Join(home, "config.json")
	for content, want := range map[string]string{
		`{"version": 99}`: "newer",
		`{"version": 1, `: "damaged",
		`{}`:              "damaged",
	} {
		write(t, path, []byte(content))
		if _, err := Open(home); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", content, err)
		}
		if a.UpdateConfig(c) == nil {
			t.Errorf("%s: overwritten", content)
		}
	}
}

func TestSecrets(t *testing.T) {
	dir := t.TempDir()
	ring := &fakeRing{}
	s := &secretStore{ring: ring, path: filepath.Join(dir, secretsFile)}
	long := strings.Repeat("private key line ü\n", 700)
	for _, value := range []string{"short", long, long + "x", "stowaway-chunks:looks:like:one", "short again"} {
		if err := s.Set("r/d/k", value); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get("r/d/k")
		if err != nil || got != value {
			t.Fatalf("got %d bytes, %v", len(got), err)
		}
	}
	if len(ring.m) != 1 {
		t.Fatalf("%d entries left over", len(ring.m))
	}
	// A failed rewrite leaves the old value.
	if err := s.Set("r/d/k", long); err != nil {
		t.Fatal(err)
	}
	ring.failSet = func(u string) error {
		if strings.HasSuffix(u, ".3") {
			return errors.New("full")
		}
		return nil
	}
	err := s.Set("r/d/k", strings.Repeat("secretvalue", 2000))
	if err == nil || strings.Contains(err.Error(), "secretvalue") {
		t.Fatal(err)
	}
	if got, err := s.Get("r/d/k"); err != nil || got != long {
		t.Fatal("old value lost", err)
	}
	ring.failSet = nil
	if err := s.Delete("r/d/k"); err != nil || len(ring.m) != 0 {
		t.Fatal(err, len(ring.m))
	}
	if _, err := s.Get("r/d/k"); !errors.Is(err, errNoSecret) {
		t.Fatal(err)
	}
	if s.plain("r") {
		t.Fatal("nothing should be in the file")
	}

	// Without a keychain the file is used.
	f := newSecretStore(dir)
	if f.ring != nil {
		t.Fatal("STOWAWAY_SECRETS=file ignored")
	}
	if err := f.Set("r/d/k", long); err != nil {
		t.Fatal(err)
	}
	if got, err := f.Get("r/d/k"); err != nil || got != long || !f.plain("r") {
		t.Fatal(err)
	}
	if err := f.Delete("r/d/k"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path); !os.IsNotExist(err) {
		t.Fatal("empty secrets file kept")
	}
}

func TestJobsAreExclusive(t *testing.T) {
	home := t.TempDir()
	a, other := newApp(t, home), newApp(t, home)
	configure(t, a, nil)
	events, stop := a.Subscribe()
	defer stop()

	block := func(ctx context.Context, r *running, _ Config) error {
		for range 100 {
			r.progress(repo.Progress{Phase: "x"})
		}
		<-ctx.Done()
		return ctx.Err()
	}
	j, err := a.startJob(JobCheck, "user", block)
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range []*App{a, other} {
		if _, err := app.startJob(JobCheck, "user", block); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
		if got, ok := app.Job(j.ID); !ok || got.State != JobRunning {
			t.Fatal("job not visible")
		}
	}
	if s, err := other.Status(context.Background()); err != nil || s.Running == nil {
		t.Fatal("other process's job not reported", err)
	}
	if other.Cancel(j.ID) == nil {
		t.Fatal("cancelled another process's job")
	}
	if err := a.Cancel(j.ID); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobCancelled)(j, nil)

	progress := 0
	for len(events) > 0 {
		if e := <-events; e.Type == "job" {
			progress++
		}
	}
	if progress > 8 {
		t.Fatalf("progress not throttled: %d events", progress)
	}

	p := finished(t, other, JobFailed)(other.startJob(JobCheck, "user", func(context.Context, *running, Config) error {
		panic("oh no")
	}))
	if !strings.Contains(p.Error, "oh no") {
		t.Fatal(p.Error)
	}
	if got := a.Jobs(); len(got) != 2 || got[0].ID != p.ID {
		t.Fatalf("history %+v", got)
	}

	// A job left running by a dead process.
	a.editHistory(func(h []Job) []Job { return append([]Job{{ID: "dead", State: JobRunning}}, h...) })
	if got, _ := other.Job("dead"); got.State != JobFailed {
		t.Fatal(got.State)
	}
	for range historyLen + 5 {
		finished(t, a, JobDone)(a.startJob(JobCheck, "user", func(context.Context, *running, Config) error { return nil }))
	}
	if n := len(a.Jobs()); n != historyLen {
		t.Fatal(n)
	}
}

func TestScheduleWeeks(t *testing.T) {
	start := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	st := state{}
	ran := map[string]int{}
	// Three weeks in steps of five minutes, every job succeeding at once.
	for now := start; now.Before(start.Add(21 * 24 * time.Hour)); now = now.Add(5 * time.Minute) {
		kind := dueJob(cfg, st, now)
		ran[kind]++
		switch kind {
		case JobBackup:
			st.LastSuccess, st.LastAttempt = now, now
			if st.FirstSuccess.IsZero() {
				st.FirstSuccess = now
			}
		case JobPrune:
			st.LastPrune, st.PruneAttempt = now, now
		case JobCheck:
			st.LastCheck, st.CheckAttempt = now, now
		}
	}
	if ran[JobBackup] < 495 || ran[JobBackup] > 505 || ran[JobPrune] < 20 || ran[JobPrune] > 22 || ran[JobCheck] != 2 {
		t.Fatal(ran)
	}
	cfg.AppendOnly, cfg.VerifyDays = true, 0
	st.LastPrune, st.LastSuccess = time.Time{}, start
	if k := dueJob(cfg, st, start.Add(time.Minute)); k != "" {
		t.Fatal("append only must not prune:", k)
	}
	st.Paused = true
	if k := dueJob(cfg, st, start.Add(1000*time.Hour)); k != "" {
		t.Fatal(k)
	}
}

func TestBackoff(t *testing.T) {
	now := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	hourly := Schedule{Mode: ScheduleInterval, EveryMinutes: 60}
	for failures, want := range map[int]time.Duration{
		1: 5 * time.Minute, 2: 10 * time.Minute, 5: 80 * time.Minute, 8: 6 * time.Hour, 60: 6 * time.Hour,
	} {
		st := state{Failures: failures, LastAttempt: now, LastSuccess: now.Add(-48 * time.Hour)}
		if got := nextBackup(hourly, st, now).Sub(now); got != want {
			t.Errorf("after %d failures: %v, want %v", failures, got, want)
		}
	}
	// A clock set back must not stop backups for a year.
	st := state{LastSuccess: now.AddDate(1, 0, 0)}
	if nextBackup(hourly, st, now).After(now) {
		t.Error("waits for the future")
	}
	if !nextBackup(Schedule{Mode: ScheduleManual}, st, now).IsZero() {
		t.Error("manual")
	}
}

func TestDailyAcrossDaylightSaving(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// 02:30 does not exist on 28 March 2027 and happens twice on 31 October.
	sch := Schedule{Mode: ScheduleDaily, At: "02:30"}
	for _, from := range []time.Time{
		time.Date(2027, 3, 26, 12, 0, 0, 0, loc), time.Date(2027, 10, 29, 12, 0, 0, 0, loc),
	} {
		st := state{LastSuccess: from}
		var days []int
		for now := from; now.Before(from.AddDate(0, 0, 4)); now = now.Add(time.Minute) {
			if next := nextBackup(sch, st, now); !next.After(now) {
				st.LastSuccess = now
				days = append(days, now.Day())
			}
		}
		var want []int
		for i := 1; i <= 4; i++ {
			want = append(want, from.AddDate(0, 0, i).Day())
		}
		if !slices.Equal(days, want) {
			t.Errorf("from %v: ran on %v, want %v", from, days, want)
		}
	}
}

func TestTickSleepBatteryAndFailure(t *testing.T) {
	a := newApp(t, t.TempDir())
	clk := &fakeClock{t: time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)}
	a.clock = clk
	a.sched.jitter = func() time.Duration { return time.Minute }
	ac := false
	a.onAC = func() bool { return ac }
	configure(t, a, func(c *Config) { c.Schedule.OnlyOnAC = true })
	tick := func() *Job {
		t.Helper()
		j, err := a.tick()
		if err != nil {
			t.Fatal(err)
		}
		if j != nil {
			finished(t, a, JobFailed)(j, nil) // the destination does not exist
		}
		return j
	}
	step := func(d time.Duration) *Job {
		t.Helper()
		var got *Job
		for ; d > 0; d -= tickEvery {
			clk.add(tickEvery)
			if j := tick(); j != nil {
				got = j
			}
		}
		return got
	}

	if tick() != nil {
		t.Fatal("ran before the delay after starting")
	}
	if step(2*time.Minute) != nil {
		t.Fatal("ran on battery")
	}
	ac = true
	if step(tickEvery) == nil {
		t.Fatal("did not run")
	}
	if step(4*time.Minute) != nil {
		t.Fatal("no backoff")
	}
	if step(2*time.Minute) == nil {
		t.Fatal("no retry")
	}

	clk.add(8 * time.Hour) // the computer sleeps
	if tick() != nil {
		t.Fatal("ran at once after waking")
	}
	if step(time.Minute) == nil {
		t.Fatal("overdue backup did not run after waking")
	}

	s, err := a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(s.Problems, "\n")
	for _, want := range []string{"Nothing has been backed up", "last backup failed", `"disk" is not working`} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in %q", want, all)
		}
	}
	if s.Healthy || !s.NextBackup.After(clk.Now()) {
		t.Errorf("%+v", s)
	}

	if err := a.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if step(10*time.Hour) != nil {
		t.Fatal("ran while paused")
	}
}

func TestStatusProblems(t *testing.T) {
	a := newApp(t, t.TempDir())
	if s, err := a.Status(context.Background()); err != nil || s.Configured || s.Healthy {
		t.Fatalf("%+v %v", s, err)
	}
	a.secrets.ring = &fakeRing{}
	configure(t, a, func(c *Config) {
		c.MonthlyBudgetUSD = 1
		c.Destinations[0].PlanID = firstPlan(t, a)
	})
	now := time.Now()
	good := func(s *state) {
		*s = state{LastSuccess: now, LastBackup: &repo.Snapshot{}, Stats: &repo.Stats{StoredBytes: 1e9}}
	}
	a.updateState(good)
	s, err := a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a.updateState(func(st *state) {
		good(st)
		st.LastSuccess = now.Add(-72 * time.Hour)
		st.CheckFailed = "pack lost"
		st.LastBackup.Stats.Errors = 3
		st.Stats.StoredBytes = 1e15
	})
	s, err = a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"damaged", "3 days old", "3 files could not be read", "budget"} {
		if i >= len(s.Problems) || !strings.Contains(s.Problems[i], want) {
			t.Fatalf("problem %d should mention %q: %q", i, want, s.Problems)
		}
	}
	want := []string{ProblemVerifyFailed, ProblemStale, ProblemPartial, ProblemOverBudget, ProblemCheaper}
	if len(s.Codes) != len(s.Problems) || !slices.Equal(s.Codes[:4], want[:4]) {
		t.Fatal(s.Codes)
	}
	a.secrets.ring = nil
	a.secrets.Set("repo.1/disk/password", "hunter22")
	s, _ = a.Status(context.Background())
	all := strings.Join(s.Problems, "\n")
	if !strings.Contains(all, "keychain") || strings.Contains(all, "hunter22") {
		t.Fatal(all)
	}
}

func firstPlan(t *testing.T, a *App) string {
	t.Helper()
	cat, err := a.catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cat.Plans {
		if p.Unsupported == "" && len(p.Tiers) == 0 && p.StorageUSDPerTBMonth > 1 {
			return p.ID
		}
	}
	t.Fatal("no plan")
	return ""
}

func TestRecommendAndCost(t *testing.T) {
	a := newApp(t, t.TempDir())
	r, err := a.Recommend(RecommendRequest{SizeGB: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Best) != 1 || r.MonthlyUSD <= 0 || r.Why == "" || len(r.Ranking) < 2 || r.CatalogDate == "" {
		t.Fatalf("%+v", r)
	}
	split, err := a.Recommend(RecommendRequest{SizeGB: 500, Data: 2, Parity: 1})
	if err != nil || len(split.Best) != 3 {
		t.Fatal(err)
	}

	dear := r.Ranking[0]
	for _, c := range r.Ranking {
		if c.Excluded == "" && len(c.Plan.Tiers) == 0 && c.Cost.TotalUSD > dear.Cost.TotalUSD {
			dear = c
		}
	}
	configure(t, a, func(c *Config) { c.Destinations[0].PlanID = dear.Plan.ID })
	rep, err := a.costReport(a.Config(), &repo.Stats{StoredBytes: 400e9, TrashBytes: 100e9})
	if err != nil {
		t.Fatal(err)
	}
	if rep.StoredGB != 500 || rep.CurrentUSD <= rep.BestUSD || rep.SavingUSD <= 0 || rep.PaybackMonths < 0 {
		t.Fatalf("%+v", rep)
	}
	small, err := a.costReport(a.Config(), &repo.Stats{StoredBytes: 1e9})
	if err != nil || small.SavingUSD != 0 && small.SavingUSD < 1 || small.SavingUSD == 0 && small.PaybackMonths != -1 {
		t.Fatal("tiny savings must not be reported", err)
	}
}

func TestAutostart(t *testing.T) {
	a := newApp(t, t.TempDir())
	if err := a.SetAutostart(true); err != nil {
		t.Fatal(err)
	}
	if on, err := a.Autostart(); err != nil || !on {
		t.Fatal(on, err)
	}
}

func TestSummaries(t *testing.T) {
	got := backupSummary(&repo.Snapshot{Stats: repo.SnapshotStats{
		Files: 5000, FilesNew: 1204, BytesNew: 3_100_000_000, BytesUploaded: 1_900_000_000, Errors: 2, Duration: 6 * time.Minute,
	}})
	want := "Backed up 1,204 new files (3.1 GB), uploaded 1.9 GB in 6 min. 2 files could not be read."
	if got != want {
		t.Fatal(got)
	}
}

// The web UI and the CLI both rely on this: without the storage class, data in
// a "cheap archive" plan would be billed at the standard price.
func TestPlanSettingsAreApplied(t *testing.T) {
	a := newApp(t, t.TempDir())
	storage.Register(storage.Type{Name: "s3", Fields: []storage.Field{{Key: "endpoint"}, {Key: "region"}, {Key: "bucket"}, {Key: "storage_class"}},
		Open: func(context.Context, storage.Config) (storage.Backend, error) { return storage.NewMem(), nil }})
	d, err := a.resolve(DestinationInput{Destination: Destination{Name: "x", PlanID: "aws-glacier-ir", Type: "s3",
		Params: map[string]string{"bucket": "b", "region": "eu-west-1"}}})
	if err != nil || d.Params["storage_class"] != "GLACIER_IR" || d.Params["endpoint"] != "s3.eu-west-1.amazonaws.com" {
		t.Errorf("%v %v", d.Params, err)
	}
	if _, err := a.resolve(DestinationInput{Destination: Destination{Name: "x", PlanID: "r2", Type: "s3",
		Params: map[string]string{"account_id": "evil.example/x"}}}); err == nil {
		t.Error("an account ID could redirect the access keys")
	}
}

// A job that waited for another process must see what that process changed.
func TestJobSeesConfigChangedWhileWaiting(t *testing.T) {
	home := t.TempDir()
	a := newApp(t, home)
	configure(t, a, nil)
	other := newApp(t, home)
	for try := 0; ; try++ {
		lock, err := other.lockJobs()
		if err != nil {
			t.Fatal(err)
		}
		c := other.Config()
		c.AppendOnly = false
		if err := other.UpdateConfig(c); err != nil {
			t.Fatal(err)
		}
		type started struct {
			j   *Job
			err error
		}
		ch := make(chan started)
		go func() {
			j, err := a.StartPrune("user", false)
			ch <- started{j, err}
		}()
		time.Sleep(15 * time.Millisecond) // it now waits for the lock
		c.AppendOnly = true
		if err := other.UpdateConfig(c); err != nil {
			t.Fatal(err)
		}
		lock.unlock()
		s := <-ch
		if errors.Is(s.err, ErrBusy) && try < 20 {
			continue // saving took longer than it waits
		}
		if s.err != nil {
			if !strings.Contains(s.err.Error(), "append only") {
				t.Fatal(s.err)
			}
			return
		}
		j, err := a.Wait(context.Background(), s.j.ID)
		if err != nil || !strings.Contains(j.Error, "append only") {
			t.Fatalf("a prune ran on a computer that must never delete: %+v %v", j, err)
		}
		return
	}
}

func TestStatusDistrustsBackupsFromTheFuture(t *testing.T) {
	a := newApp(t, t.TempDir())
	a.secrets.ring = &fakeRing{}
	configure(t, a, func(c *Config) { c.Schedule = Schedule{Mode: ScheduleManual}; c.PriceWatch = false })
	a.updateState(func(s *state) { s.LastSuccess = time.Now().AddDate(1, 0, 0) })
	s, err := a.Status(context.Background())
	if err != nil || s.Healthy || !slices.Contains(s.Codes, ProblemStale) {
		t.Errorf("%+v %v", s, err)
	}
}
