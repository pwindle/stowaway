package app

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

// withCopy is a computer with a main backup and a copy, both empty.
func withCopy(t *testing.T) (a *App, clk *fakeClock, src, mainDir, copyDir string, want map[string][]byte) {
	t.Helper()
	a = newApp(t, t.TempDir())
	clk = &fakeClock{t: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)}
	a.clock = clk
	src, want = sources(t)
	root := t.TempDir()
	mainDir, copyDir = filepath.Join(root, "main"), filepath.Join(root, "usb")
	setup(t, a, src, Redundancy{}, local("cloud", mainDir))
	if err := a.AddCopy(context.Background(), local("usb", copyDir)); err != nil {
		t.Fatal(err)
	}
	return a, clk, src, mainDir, copyDir, want
}

func packs(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(filepath.Join(dir, "data"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

func hide(t *testing.T, dir string) (back func()) {
	t.Helper()
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
	}
}

func checkRestored(t *testing.T, target, src string, want map[string][]byte) {
	t.Helper()
	snap, err := repo.SnapshotPath(src)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(snap), filepath.FromSlash(name)))
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s was not restored: %v", name, err)
		}
	}
}

func copyOf(t *testing.T, a *App) (CopyStatus, *Status) {
	t.Helper()
	s, err := a.Status(context.Background())
	if err != nil || len(s.Copies) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	return s.Copies[0], s
}

func TestCopyIsFilledDuringTheBackup(t *testing.T) {
	t.Parallel()
	a, _, src, mainDir, copyDir, want := withCopy(t)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if m, c := packs(t, mainDir), packs(t, copyDir); len(m) == 0 || len(m) != len(c) {
		t.Fatalf("%d packs in the main backup, %d at the copy", len(m), len(c))
	}
	if c, _ := copyOf(t, a); c.Current {
		t.Error("the copy lacks the snapshot and must not count as current")
	}
	if kind := dueJob(a.Config(), a.loadState(), a.now()); kind != JobCopy {
		t.Fatalf("due: %q", kind)
	}
	j := finished(t, a, JobDone)(a.startCopy("schedule", "", false))
	if strings.Contains(j.Summary, "MB)") || !strings.Contains(j.Summary, `"usb" is up to date`) {
		t.Errorf("the packs were copied again: %s", j.Summary)
	}
	if c, s := copyOf(t, a); !c.Current || c.Away || c.Down != "" || c.Verified.IsZero() || !s.Healthy {
		t.Errorf("%+v %v", c, s.Problems)
	}

	target := t.TempDir()
	j = finished(t, a, JobDone)(a.StartRestoreFrom("usb", repo.RestoreOptions{SnapshotID: "latest", Target: target}))
	if !strings.Contains(j.Summary, `copy "usb".`) {
		t.Error(j.Summary)
	}
	checkRestored(t, target, src, want)
	if _, err := a.StartRestoreFrom("nosuch", repo.RestoreOptions{}); !errors.Is(err, repo.ErrNotFound) {
		t.Error(err)
	}

	// The copy is a complete backup for another computer, too.
	b := newApp(t, t.TempDir())
	res, err := b.Setup(context.Background(), SetupRequest{Destinations: []DestinationInput{local("found", copyDir)},
		Existing: true, Passphrase: passphrase, Sources: []string{src}})
	if err != nil || res.Snapshots != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if p := b.Config().Retention; !reflect.DeepEqual(p, repo.Policy{}) {
		t.Errorf("connecting would thin out what is there: %+v", p)
	}
}

func TestCopyOnAnUnpluggedDrive(t *testing.T) {
	t.Parallel()
	a, clk, src, _, copyDir, _ := withCopy(t)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartCopy("", false))
	back := hide(t, copyDir)

	clk.add(15 * day)
	write(t, filepath.Join(src, "new.txt"), []byte("new"))
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if _, err := os.Stat(copyDir); err == nil {
		t.Fatal("the folder of an unplugged drive was created")
	}
	if copyDue(a.Config(), a.loadState(), a.now()) {
		t.Error("a drive that is away must not start jobs")
	}
	c, s := copyOf(t, a)
	if !c.Away || c.Current || !slices.Contains(s.Codes, ProblemCopyStale) || !s.Healthy {
		t.Errorf("%+v %v healthy=%v", c, s.Problems, s.Healthy)
	}
	j := finished(t, a, JobFailed)(a.StartCopy("usb", false))
	if j.Error == "" {
		t.Error("asking for the copy must say why it does not work")
	}

	back()
	clk.add(2 * time.Hour)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	a.updateState(func(s *state) { s.CopyAfter = time.Time{} })
	job, err := a.tick() // the first tick only looks around
	if job == nil && err == nil {
		job, err = a.tick()
	}
	if j := finished(t, a, JobDone)(job, err); j.Kind != JobCopy {
		t.Fatal(j.Kind)
	}
	if c, s := copyOf(t, a); !c.Current || c.Down != "" || !s.Healthy || slices.Contains(s.Codes, ProblemCopyStale) {
		t.Errorf("%+v %v", c, s.Problems)
	}
}

func TestCopyStandsInForTheMainBackup(t *testing.T) {
	t.Parallel()
	a, _, src, mainDir, _, want := withCopy(t)
	snap := finished(t, a, JobDone)(a.StartBackup("user", false)).SnapshotID
	finished(t, a, JobDone)(a.StartCopy("", false))
	back := hide(t, mainDir)
	a.retire()

	ctx := context.Background()
	r, err := a.Repo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snaps, err := r.Snapshots(ctx); err != nil || len(snaps) != 1 || snaps[0].ID != snap {
		t.Fatalf("%v %v", snaps, err)
	}
	if _, _, err := r.AddRecoveryKey(ctx); !errors.Is(err, errReadOnly) {
		t.Error("the copy was changed on its own:", err)
	}
	target := t.TempDir()
	j := finished(t, a, JobDone)(a.StartRestore(repo.RestoreOptions{SnapshotID: "latest", Target: target}))
	if !strings.Contains(j.Summary, "could not be reached") {
		t.Error(j.Summary)
	}
	checkRestored(t, target, src, want)
	finished(t, a, JobFailed)(a.StartBackup("user", false))
	a.updateState(func(s *state) { s.Copies = nil }) // as if the copy lacked something
	finished(t, a, JobFailed)(a.startCopy("schedule", "", false))
	if st := a.loadState(); copyDue(a.Config(), st, a.now().Add(time.Minute)) || !copyDue(a.Config(), st, a.now().Add(2*time.Hour)) {
		t.Error("without the main backup copying must be tried again, but not at once")
	}

	back()
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if r, err = a.Repo(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.AddRecoveryKey(ctx); err != nil {
		t.Error("still on the copy:", err)
	}
}

func TestCopyKeepsWhatWasDeleted(t *testing.T) {
	t.Parallel()
	a, clk, src, _, copyDir, _ := withCopy(t)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartCopy("", false))
	before := packs(t, copyDir)

	if err := os.Remove(filepath.Join(src, "sub", "b.bin")); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateConfig(func() Config { c := a.Config(); c.Retention = repo.Policy{Last: 1}; return c }()); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	a.updateState(func(s *state) { s.Alarm = nil })
	finished(t, a, JobDone)(a.StartPrune("user", false)) // to the trash
	clk.add(8 * day)
	finished(t, a, JobDone)(a.StartPrune("user", false)) // really gone
	finished(t, a, JobDone)(a.StartCopy("", false))
	for _, p := range before {
		if _, err := os.Stat(p); err != nil {
			t.Fatal("the copy lost data at once:", err)
		}
	}

	clk.add(31 * day)
	a.updateState(func(s *state) { s.Alarm = &alarm{} })
	finished(t, a, JobDone)(a.StartCopy("", false))
	if len(packs(t, copyDir)) < len(before) {
		t.Fatal("the copy deleted data during an alarm")
	}
	a.updateState(func(s *state) { s.Alarm = nil })
	j := finished(t, a, JobDone)(a.StartCopy("", false))
	if !strings.Contains(j.Summary, "removed") {
		t.Error(j.Summary)
	}
	if _, err := os.Stat(before[0]); err == nil && len(before) == 1 {
		t.Error("nothing was removed after the waiting time")
	}
	finished(t, a, JobDone)(a.StartRestoreFrom("usb", repo.RestoreOptions{SnapshotID: "latest", Target: t.TempDir()}))
}

func TestCopyRepairsDamage(t *testing.T) {
	t.Parallel()
	a, _, src, mainDir, copyDir, want := withCopy(t)
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartCopy("", false))
	flip := func(path string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b[len(b)/2] ^= 1
		write(t, path, b)
	}
	flip(packs(t, copyDir)[0])
	if j := finished(t, a, JobDone)(a.StartCopy("usb", true)); !strings.Contains(j.Summary, "replaced 1 damaged object") {
		t.Error(j.Summary)
	}
	target := t.TempDir()
	finished(t, a, JobDone)(a.StartRestoreFrom("usb", repo.RestoreOptions{SnapshotID: "latest", Target: target}))
	checkRestored(t, target, src, want)

	flip(packs(t, copyDir)[0])
	flip(packs(t, mainDir)[0])
	finished(t, a, JobFailed)(a.StartCopy("usb", true))
	if _, s := copyOf(t, a); !slices.Contains(s.Codes, ProblemCopyDamaged) || s.Healthy {
		t.Errorf("%v", s.Problems)
	}
}

func TestAddCopyRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _, src, mainDir, copyDir, _ := withCopy(t)
	root := t.TempDir()
	other := newApp(t, t.TempDir())
	setup(t, other, src, Redundancy{}, local("x", filepath.Join(root, "other")))
	for name, d := range map[string]DestinationInput{
		"the place of the backup": local("a", mainDir),
		"the place of a copy":     local("a", copyDir),
		"a name in use":           local("cloud", filepath.Join(root, "new")),
		"another backup":          local("a", filepath.Join(root, "other")),
		"an unknown type":         {Destination: Destination{Name: "a", Type: "tape"}},
	} {
		if err := a.AddCopy(ctx, d); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if link := filepath.Join(root, "link"); os.Symlink(mainDir, link) == nil {
		if err := a.AddCopy(ctx, local("a", link)); err == nil || !strings.Contains(err.Error(), "same place") {
			t.Error("the same place by another path:", err)
		}
	}
	if len(a.Config().Copies) != 1 {
		t.Errorf("%+v", a.Config().Copies)
	}

	if err := a.RemoveCopy("nosuch"); !errors.Is(err, repo.ErrNotFound) {
		t.Error(err)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartCopy("", false))
	if err := a.RemoveCopy("usb"); err != nil {
		t.Fatal(err)
	}
	if len(packs(t, copyDir)) == 0 || len(a.Config().Copies) != 0 {
		t.Error("removing a copy must only forget it")
	}
	if _, err := a.StartCopy("", false); err == nil {
		t.Error("there is no copy")
	}
	if err := a.AddCopy(ctx, local("usb again", copyDir)); err != nil {
		t.Error("an earlier copy of the same backup must be welcome:", err)
	}
}

func TestCopySurvivesAMove(t *testing.T) {
	t.Parallel()
	a, _, src, _, _, want := withCopy(t)
	cfg := a.Config()
	if err := a.secrets.Set(secretUser(cfg.SecretRef, "usb", "password"), "hunter2"); err != nil {
		t.Fatal(err)
	}
	if err := a.editConfig(func(c Config) (Config, error) { c.Copies[0].SecretKeys = []string{"password"}; return c, nil }); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if _, err := a.StartMove([]DestinationInput{local("usb", t.TempDir())}, Redundancy{}); err == nil {
		t.Error("the name of the copy was taken")
	}
	finished(t, a, JobDone)(a.StartMove([]DestinationInput{local("new", filepath.Join(t.TempDir(), "n"))}, Redundancy{}))
	next := a.Config()
	if v, err := a.secrets.Get(secretUser(next.SecretRef, "usb", "password")); next.SecretRef == cfg.SecretRef || v != "hunter2" {
		t.Errorf("the credentials of the copy were lost: %q %v", v, err)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	target := t.TempDir()
	// The folder needs no password, and says so.
	if err := a.editConfig(func(c Config) (Config, error) { c.Copies[0].SecretKeys = nil; return c, nil }); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartCopy("", false))
	finished(t, a, JobDone)(a.StartRestoreFrom("usb", repo.RestoreOptions{SnapshotID: "latest", Target: target}))
	checkRestored(t, target, src, want)
}

func TestCopyOfASplitBackup(t *testing.T) {
	t.Parallel()
	a := newApp(t, t.TempDir())
	src, want := sources(t)
	root := t.TempDir()
	setup(t, a, src, Redundancy{Data: 2, Parity: 1}, local("a", filepath.Join(root, "a")), local("b", filepath.Join(root, "b")), local("c", filepath.Join(root, "c")))
	if err := a.AddCopy(context.Background(), local("usb", filepath.Join(root, "usb"))); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	finished(t, a, JobDone)(a.StartCopy("", true))
	for _, n := range []string{"a", "b"} {
		hide(t, filepath.Join(root, n))
	}
	target := t.TempDir()
	finished(t, a, JobDone)(a.StartRestore(repo.RestoreOptions{SnapshotID: "latest", Target: target}))
	checkRestored(t, target, src, want)
}

// failing fails every write.
type failing struct {
	storage.Backend
	puts int
}

func (f *failing) Put(context.Context, string, []byte) error {
	f.puts++
	return storage.Permanent(errors.New("disk full"))
}
func (f *failing) Close() error { return nil }

func TestAFullCopyDoesNotStopTheBackup(t *testing.T) {
	t.Parallel()
	a := newApp(t, t.TempDir())
	main, bad := storage.NewMem(), &failing{}
	c := &tee{Backend: main, app: a, copies: map[string]storage.Backend{"usb": bad}}
	ctx := context.Background()
	for _, k := range []string{"data/aa/1", "data/aa/2", "index/1"} {
		if err := c.Put(ctx, k, []byte("x")); err != nil {
			t.Fatal(err)
		}
		if _, err := main.Stat(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if bad.puts != 1 {
		t.Errorf("tried a broken copy %d times", bad.puts)
	}
}

func TestHistoryChoices(t *testing.T) {
	t.Parallel()
	a := newApp(t, t.TempDir())
	src, _ := sources(t)
	req := SetupRequest{Destinations: []DestinationInput{local("disk", filepath.Join(t.TempDir(), "d"))},
		Passphrase: passphrase, Sources: []string{src}, History: "fortnight"}
	if _, err := a.Setup(context.Background(), req); err == nil || !strings.Contains(err.Error(), "forever") {
		t.Fatal(err)
	}
	req.History = "forever"
	if _, err := a.Setup(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if b := newApp(t, a.Home()); !b.Config().Retention.IsZero() {
		t.Errorf("%+v", b.Config().Retention)
	}
	last := -1
	for _, c := range HistoryChoices() {
		if c.ExtraPercent <= last && c.ID != DefaultHistory {
			t.Error("the choices must go from cheap to expensive:", c.ID)
		}
		last = c.ExtraPercent
	}
	if p, err := historyPolicy(DefaultHistory); err != nil || p.Monthly != repo.DefaultPolicy.Monthly {
		t.Error(p, err)
	}
}

func TestUsageAndBackblaze(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newApp(t, t.TempDir())
	a.otherDirs = otherDirs{t.TempDir(), t.TempDir(), []string{t.TempDir()}}
	if apps := a.BackupApps(); len(apps) != 0 {
		t.Error(apps)
	}
	for _, id := range []string{Backblaze, FileHistory, Duplicati} {
		if _, err := a.BackupAppSettings(id); !errors.Is(err, backupapp.ErrNotFound) {
			t.Error(id, err)
		}
		if _, err := a.BackupAppHistory(ctx, id, nil, nil); !errors.Is(err, backupapp.ErrNotFound) {
			t.Error(id, err)
		}
	}
	if _, err := a.BackupAppSettings("x"); !errors.Is(err, repo.ErrNotFound) {
		t.Error(err)
	}
	src, _ := sources(t)
	write(t, filepath.Join(src, "m.gguf"), make([]byte, 1000))
	u, err := a.Usage(ctx, []string{src}, []string{"group:ai_models"}, false, nil)
	if err != nil || u.Files != 2 || u.Bytes != 5+3<<20 {
		t.Errorf("%+v %v", u, err)
	}
	if _, err := a.Usage(ctx, []string{"docs"}, nil, false, nil); err == nil {
		t.Error("a relative path was accepted")
	}
	c := a.Config()
	c.Destinations, c.Redundancy, c.Sources, c.Excludes = []Destination{{Name: "a", Type: "local"}}, Redundancy{Data: 1}, []string{src}, []string{"group:games"}
	if err := c.validate(); err != nil {
		t.Error("groups must be valid excludes:", err)
	}
}

func TestAlmostFull(t *testing.T) {
	t.Parallel()
	a, _, _, _, _, _ := withCopy(t)
	c := a.Config()
	c.Destinations[0].PlanID = "hetzner-storagebox"
	c.Copies[0].PlanID = "b2" // has no fixed size
	for gb, want := range map[int64]int{100: 0, 840: 0, 860: 1, 999: 1, 1200: 0, 4500: 1} {
		got := a.almostFull(c, &repo.Stats{StoredBytes: gb * 1e9})
		if len(got) != want || want == 1 && !strings.Contains(got[0], c.Destinations[0].Name) {
			t.Errorf("%d GB: %q", gb, got)
		}
	}
	if got := a.almostFull(c, nil); got != nil {
		t.Error(got)
	}
}

// Another program is found, taken over and measured through the app.
func TestOtherBackupApps(t *testing.T) {
	t.Parallel()
	a := newApp(t, t.TempDir())
	dir, src := t.TempDir(), t.TempDir()
	a.otherDirs = otherDirs{fileHistory: dir}
	conf := `<DataProtectionUserConfig><UserFolder>` + src + `</UserFolder><Target><TargetUrl>` + dir + `</TargetUrl><TargetBackupStorePath>me/PC/Data</TargetBackupStorePath></Target></DataProtectionUserConfig>`
	write(t, filepath.Join(dir, "Config1.xml"), []byte(conf))
	if apps := a.BackupApps(); len(apps) != 1 || apps[0].ID != FileHistory || apps[0].Logs || apps[0].Hint == "" {
		t.Errorf("without its drive: %+v", apps)
	}
	write(t, filepath.Join(dir, "FileHistory", "me", "PC", "Data", "other", "a (2026_01_01 00_00_00 UTC).txt"), make([]byte, 5))
	if apps := a.BackupApps(); len(apps) != 1 || !apps[0].Logs || apps[0].Hint != "" {
		t.Errorf("%+v", apps)
	}
	s, err := a.BackupAppSettings(FileHistory)
	if err != nil || len(s.Sources) != 1 || s.Sources[0] != src {
		t.Fatal(s, err)
	}
	h, err := a.BackupAppHistory(context.Background(), FileHistory, s.Sources, s.Excludes)
	if err != nil || h.Bytes != 5 || len(h.OldVersions) != len(HistoryChoices()) {
		t.Error(h, err)
	}
}
