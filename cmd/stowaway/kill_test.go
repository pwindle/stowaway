package main

// These tests start the real program as a child process and kill it (SIGKILL,
// TerminateProcess) in the middle of its work. The child is this test binary,
// which init turns into the program. STOWAWAY_KILLS=<n> asks for about n kills
// instead of one round of every kill point.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

const killChildEnv = "STOWAWAY_KILL_CHILD"

func init() {
	if os.Getenv(killChildEnv) == "1" {
		main()
		os.Exit(0)
	}
}

const (
	killPass       = "correct horse battery staple"
	defaultKills   = 29 // one round of all scenarios
	killPartial    = ".stowaway-partial-"
	killWaitLimit  = 90 * time.Second
	killPollPeriod = 500 * time.Microsecond
)

var killTally = struct {
	sync.Mutex
	hit, missed map[string]int
}{hit: map[string]int{}, missed: map[string]int{}}

func tally(m map[string]int, key string) {
	killTally.Lock()
	defer killTally.Unlock()
	m[key]++
}

// ---- a computer with its own home, source folder and destination ----

type killWorld struct {
	root, home, src, dest string
	env                   []string
}

func newKillWorld(t *testing.T) *killWorld {
	t.Helper()
	root := t.TempDir()
	w := &killWorld{root: root, home: filepath.Join(root, "home"), src: filepath.Join(root, "src"), dest: filepath.Join(root, "dest")}
	pd := filepath.Join(root, "programdata")
	for _, d := range []string{w.home, w.src, pd} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w.env = append(os.Environ(), killChildEnv+"=1", "STOWAWAY_HOME="+w.home, "STOWAWAY_SECRETS=file",
		"ProgramData="+pd, "STOWAWAY_KILL_PASS="+killPass)
	return w
}

func (w *killWorld) command(args ...string) *exec.Cmd {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env, cmd.Dir = w.env, w.root
	return cmd
}

func (w *killWorld) run(args ...string) result {
	ctx, cancel := context.WithTimeout(context.Background(), killWaitLimit)
	defer cancel()
	exe, _ := os.Executable()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env, cmd.Dir = w.env, w.root
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	err := cmd.Run()
	code := 0
	if err != nil {
		code = -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
	}
	return result{code, out.String(), errw.String()}
}

func (w *killWorld) ok(t *testing.T, args ...string) result {
	t.Helper()
	r := w.run(args...)
	if r.code != exitOK {
		t.Fatalf("stowaway %q: code %d\nstdout: %s\nstderr: %s", args, r.code, r.out, r.err)
	}
	return r
}

// setup creates the backup with the program itself (32 MiB packs), or with small
// packs so that there are many objects and index writes to kill between.
func (w *killWorld) setup(t *testing.T, packSize int) {
	t.Helper()
	args := []string{"setup", "--non-interactive", "--type", "local", "--param", "path=" + w.dest,
		"--source", w.src, "--passphrase", "env:STOWAWAY_KILL_PASS", "--schedule", "manual"}
	if packSize == 0 {
		args = append(args, "--recovery-key-file", filepath.Join(w.root, "recovery.txt"))
	} else {
		be, err := storage.Open(context.Background(), storage.Config{Type: "local", Params: map[string]string{"path": w.dest}})
		if err != nil {
			t.Fatal(err)
		}
		defer be.Close()
		if _, _, err := repo.Init(context.Background(), be, repo.InitOptions{Passphrase: killPass, PackSize: packSize}); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--existing")
	}
	w.ok(t, args...)
	w.ok(t, "config", "set", "notify.desktop", "false") // no pop-ups on the real desktop
}

// ---- files ----

type manifest map[string][32]byte // slash path below the folder -> content

func writeRandom(t *testing.T, p string, size int, rng *rand.ChaCha8) {
	t.Helper()
	b := make([]byte, size)
	rng.Read(b)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newRNG() *rand.ChaCha8 {
	var seed [32]byte
	for i := range seed {
		seed[i] = byte(rand.Uint32())
	}
	return rand.NewChaCha8(seed)
}

// fill writes small files of mixed size and a few large ones, all incompressible.
func fill(t *testing.T, dir string, small, smallMax, large, largeSize int) {
	t.Helper()
	rng := newRNG()
	for i := range small {
		writeRandom(t, filepath.Join(dir, fmt.Sprintf("d%02d", i%11), fmt.Sprintf("f%04d.bin", i)), 1+rand.IntN(smallMax), rng)
	}
	for i := range large {
		writeRandom(t, filepath.Join(dir, "large", fmt.Sprintf("big%02d.bin", i)), largeSize, rng)
	}
}

func readManifest(t *testing.T, dir string) manifest {
	t.Helper()
	m := manifest{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		m[filepath.ToSlash(rel)] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func sameFiles(t *testing.T, what string, got, want manifest) {
	t.Helper()
	bad := []string{}
	for p, h := range want {
		if g, ok := got[p]; !ok {
			bad = append(bad, "missing "+p)
		} else if g != h {
			bad = append(bad, "differs "+p)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			bad = append(bad, "extra "+p)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatalf("%s: %d files wrong, e.g. %q", what, len(bad), bad[:min(len(bad), 5)])
	}
}

// restoredDir is where "restore --to target src" puts the folder src.
func restoredDir(target, src string) string {
	vol := filepath.VolumeName(src)
	return filepath.Join(target, strings.TrimSuffix(vol, ":"), strings.TrimPrefix(src, vol))
}

func (w *killWorld) snapshots(t *testing.T) []repo.Snapshot {
	t.Helper()
	return decode[[]repo.Snapshot](t, w.ok(t, "snapshots", "--json"))
}

func (w *killWorld) restoreAndCompare(t *testing.T, id string, want manifest) {
	t.Helper()
	target, err := os.MkdirTemp(w.root, "verify-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(target)
	w.ok(t, "restore", "--snapshot", id, "--to", target, w.src)
	sameFiles(t, "restore of snapshot "+shortID(id), readManifest(t, restoredDir(target, w.src)), want)
}

// ---- what is in the destination ----

type destState struct {
	data, index, snapshots, trash, locks int
	dataBytes                            int64
	tmp                                  []string
	indexNames                           map[string]bool
}

func scanDest(dest string) destState {
	s := destState{indexNames: map[string]bool{}}
	filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // files come and go while it runs
		}
		if strings.HasPrefix(d.Name(), "~tmp-") {
			s.tmp = append(s.tmp, p)
			return nil
		}
		rel, _ := filepath.Rel(dest, p)
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		switch top {
		case "data":
			s.data++
			if fi, err := d.Info(); err == nil {
				s.dataBytes += fi.Size()
			}
		case "index":
			s.index++
			s.indexNames[d.Name()] = true
		case "snapshots":
			s.snapshots++
		case "trash":
			s.trash++
		case "locks":
			s.locks++
		}
		return nil
	})
	return s
}

// ---- killing ----

// killAt starts the program and kills it shortly after when says so. It reports
// false if the program was done first, which must then have gone well.
func (w *killWorld) killAt(t *testing.T, when func() bool, delay time.Duration, args ...string) bool {
	t.Helper()
	cmd := w.command(args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	finished := func(err error) bool {
		if err != nil {
			t.Fatalf("stowaway %q failed by itself: %v\n%s", args, err, out.String())
		}
		return false
	}
	deadline := time.Now().Add(killWaitLimit)
	for !when() {
		select {
		case err := <-done:
			return finished(err)
		case <-time.After(killPollPeriod):
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			<-done
			t.Fatalf("stowaway %q: the moment to kill it never came\n%s", args, out.String())
		}
	}
	select {
	case err := <-done:
		return finished(err)
	case <-time.After(delay):
	}
	cmd.Process.Kill()
	err := <-done
	return err != nil // nil: it ended just before the kill
}

// stateValid checks that every settings and state file can still be read.
func (w *killWorld) stateValid(t *testing.T) {
	t.Helper()
	filepath.WalkDir(w.home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "cache" {
				return filepath.SkipDir // sealed objects, checked by being used
			}
			return nil
		}
		if n := d.Name(); strings.HasSuffix(n, ".json") || strings.HasSuffix(n, ".json.bak") {
			b, err := os.ReadFile(p)
			if err != nil || !json.Valid(b) {
				t.Errorf("%s is damaged after the kill: %v %q", n, err, b)
			}
		}
		return nil
	})
	w.ok(t, "status", "--json")
	w.ok(t, "config", "show")
}

// noRunningJobs looks at the job history on disk. The service tells that a job
// is done a moment before it has saved that, so give it that moment.
func (w *killWorld) noRunningJobs(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var jobs []app.Job
		b, err := os.ReadFile(filepath.Join(w.home, "jobs.json"))
		if err == nil {
			err = json.Unmarshal(b, &jobs)
		}
		running := ""
		for _, j := range jobs {
			if j.State == app.JobRunning {
				running = j.ID + " (" + j.Kind + ")"
			}
		}
		if err == nil && running == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("jobs.json: %v, still marked as running: %q", err, running)
			return
		}
	}
}

type backupJob struct {
	State  string        `json:"state"`
	Result repo.Snapshot `json:"result"`
}

func (w *killWorld) backup(t *testing.T) backupJob {
	t.Helper()
	j := decode[backupJob](t, w.ok(t, "backup", "--json"))
	if j.State != app.JobDone {
		t.Fatalf("backup ended as %q", j.State)
	}
	return j
}

func (w *killWorld) checkAll(t *testing.T) {
	t.Helper()
	w.ok(t, "check", "--read-data")
}

// tempsGetCleaned makes leftovers in the destination look a day old, and expects
// the next command that opens it to remove them.
func (w *killWorld) tempsGetCleaned(t *testing.T) {
	t.Helper()
	tmp := scanDest(w.dest).tmp
	if len(tmp) == 0 {
		return
	}
	old := time.Now().Add(-25 * time.Hour)
	for _, p := range tmp {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	w.ok(t, "snapshots")
	if left := scanDest(w.dest).tmp; len(left) > 0 {
		t.Errorf("temporary files older than a day stay in the destination: %v", left)
	}
	t.Logf("%d temporary files in the destination, removed once a day old", len(tmp))
}

// reportHomeTemps logs temporary files of interrupted writes of settings and
// state. The app removes them once they are an hour old.
func (w *killWorld) reportHomeTemps(t *testing.T) {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(w.home, "*.tmp-*"))
	if len(m) > 0 {
		t.Logf("NOTE: temporary files left in the home folder: %d, e.g. %s", len(m), filepath.Base(m[0]))
	}
}

func jitter(limit time.Duration) time.Duration { return rand.N(limit + 1) }

// ---- the scenarios ----

func TestKill(t *testing.T) {
	if testing.Short() {
		t.Skip("starts and kills many processes")
	}
	rounds := 1
	if n, err := strconv.Atoi(os.Getenv("STOWAWAY_KILLS")); err == nil && n > 0 {
		rounds = max(1, (n+defaultKills-1)/defaultKills)
	}
	slots := make(chan struct{}, 4)
	start := func(t *testing.T, name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			f(t)
		})
	}
	t.Run("all", func(t *testing.T) {
		firstSrc := t.TempDir()
		fill(t, firstSrc, 300, 600<<10, 5, 8<<20) // about 130 MB
		firstWant := readManifest(t, firstSrc)
		for r := range rounds {
			for _, c := range firstKills {
				start(t, fmt.Sprintf("first/%s/%d", c.name, r), func(t *testing.T) { killFirst(t, c, firstSrc, firstWant) })
			}
			start(t, fmt.Sprintf("incremental/%d", r), killIncremental)
			start(t, fmt.Sprintf("prune/%d", r), killPrune)
			start(t, fmt.Sprintf("restore/%d", r), killRestore)
			start(t, fmt.Sprintf("serve/%d", r), killServe)
		}
	})
	killTally.Lock()
	defer killTally.Unlock()
	hits := 0
	for _, n := range killTally.hit {
		hits += n
	}
	t.Logf("kills that hit a running process: %d, by phase: %v", hits, killTally.hit)
	t.Logf("kill points where the process was done first: %v", killTally.missed)
}

// ---- first backup ----

type firstKill struct {
	name  string
	pack  int // 0: the default of the program
	times int // kills in a row before the run that may finish
	when  func(s destState) bool
	delay time.Duration // upper bound of a random delay
}

const smallPack = 1 << 20

var firstKills = []firstKill{
	{"starting", 0, 1, func(s destState) bool { return s.locks > 0 }, 30 * time.Millisecond},
	{"reading", 0, 1, func(s destState) bool { return s.locks > 0 }, 400 * time.Millisecond},
	{"data1", 0, 1, func(s destState) bool { return s.data >= 1 }, 20 * time.Millisecond},
	{"data2", 0, 1, func(s destState) bool { return s.data >= 2 }, 100 * time.Millisecond},
	{"midput", 0, 1, func(s destState) bool { return s.data >= 1 && len(s.tmp) > 0 }, 0},
	{"index", 0, 1, func(s destState) bool { return s.index > 0 }, 2 * time.Millisecond},
	{"snapshot", 0, 1, func(s destState) bool { return s.snapshots > 0 }, 10 * time.Millisecond},
	{"small-data10", smallPack, 1, func(s destState) bool { return s.data >= 10 }, 10 * time.Millisecond},
	{"small-beforeindex", smallPack, 1, func(s destState) bool { return s.data >= 30 }, 0},
	{"small-index1", smallPack, 1, func(s destState) bool { return s.index >= 1 }, 30 * time.Millisecond},
	{"small-data75", smallPack, 1, func(s destState) bool { return s.data >= 75 }, 10 * time.Millisecond},
	{"small-thrice", smallPack, 3, func(s destState) bool { return s.data >= 22 }, 50 * time.Millisecond},
}

func backupPhase(before, now destState) string {
	p := "uploading, none of it indexed"
	switch {
	case now.snapshots > before.snapshots:
		p = "after the snapshot was written"
	case now.index > before.index && now.data > before.data:
		p = "uploading or finishing, some indexed"
	case now.data == before.data && now.locks == 0:
		p = "before the lock"
	case now.data == before.data:
		p = "opening, scanning, reading"
	}
	if len(now.tmp) > len(before.tmp) {
		p += " (mid-write)"
	}
	return p
}

func killFirst(t *testing.T, c firstKill, src string, want manifest) {
	w := newKillWorld(t)
	w.src = src // read only, shared by all first backups
	w.setup(t, c.pack)
	var before destState
	killed := 0
	for i := range c.times {
		before = scanDest(w.dest)
		// Each further kill waits for that many new objects, or it would fire at once.
		when := func() bool {
			s := scanDest(w.dest)
			s.data -= before.data * min(i, 1)
			return c.when(s)
		}
		if !w.killAt(t, when, jitter(c.delay), "backup") {
			tally(killTally.missed, "first/"+c.name)
			break
		}
		killed++
		now := scanDest(w.dest)
		phase := backupPhase(before, now)
		tally(killTally.hit, "first backup: "+phase)
		t.Logf("kill %d while %s: %d data objects (%d bytes), %d index, %d snapshots, %d locks, %d temp",
			i+1, phase, now.data, now.dataBytes, now.index, now.snapshots, now.locks, len(now.tmp))
		w.stateValid(t)
	}
	left := scanDest(w.dest)
	survivors := w.snapshots(t)
	j := w.backup(t) // without any unlocking
	w.noRunningJobs(t)
	after := scanDest(w.dest)
	if killed > 0 {
		t.Logf("RESUME: %d bytes of data in the destination before the next run, it uploaded %d, now %d (indexed before: %v)",
			left.dataBytes, j.Result.Stats.BytesUploaded, after.dataBytes, left.index > 0)
	}
	if after.locks != 0 {
		t.Errorf("%d locks are left after a completed backup", after.locks)
	}
	w.checkAll(t)
	list := w.snapshots(t)
	if len(list) != len(survivors)+1 {
		t.Fatalf("%d snapshots, %d before the last backup", len(list), len(survivors))
	}
	for _, s := range list {
		w.restoreAndCompare(t, s.ID, want)
	}
	w.tempsGetCleaned(t)
	w.reportHomeTemps(t)
}

// ---- incremental backups ----

// churn changes, deletes, renames and adds files.
func churn(t *testing.T, dir string) {
	t.Helper()
	var files []string
	for p := range readManifest(t, dir) {
		files = append(files, filepath.Join(dir, filepath.FromSlash(p)))
	}
	sort.Strings(files)
	rng := newRNG()
	for i, p := range files {
		var err error
		switch i % 7 {
		case 0:
			writeRandom(t, p, 1+rand.IntN(600<<10), rng)
		case 1:
			err = os.Remove(p)
		case 2:
			err = os.Rename(p, p+".renamed")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	round := rand.IntN(1 << 30)
	for i := range 60 {
		writeRandom(t, filepath.Join(dir, fmt.Sprintf("new%d", round), fmt.Sprintf("n%03d.bin", i)), 1+rand.IntN(900<<10), rng)
	}
}

func killIncremental(t *testing.T) {
	w := newKillWorld(t)
	fill(t, w.src, 140, 300<<10, 2, 6<<20)
	w.setup(t, smallPack)
	known := map[string]manifest{w.backup(t).Result.ID: readManifest(t, w.src)}
	points := []struct {
		name  string
		when  func(before, now destState) bool
		delay time.Duration
	}{
		{"data3", func(b, n destState) bool { return n.data >= b.data+3 }, 10 * time.Millisecond},
		{"index", func(b, n destState) bool { return n.index > b.index }, 5 * time.Millisecond},
		{"snapshot", func(b, n destState) bool { return n.snapshots > b.snapshots }, 10 * time.Millisecond},
	}
	for _, c := range points {
		churn(t, w.src)
		want := readManifest(t, w.src)
		before := scanDest(w.dest)
		if w.killAt(t, func() bool { return c.when(before, scanDest(w.dest)) }, jitter(c.delay), "backup") {
			phase := backupPhase(before, scanDest(w.dest))
			tally(killTally.hit, "incremental: "+phase)
			t.Logf("%s: killed while %s", c.name, phase)
		} else {
			tally(killTally.missed, "incremental/"+c.name)
		}
		w.stateValid(t)
		// A snapshot written by the killed run is as good as any other.
		for _, s := range w.snapshots(t) {
			if known[s.ID] == nil {
				known[s.ID] = want
			}
		}
		known[w.backup(t).Result.ID] = want
		w.noRunningJobs(t)
		w.checkAll(t)
		list := w.snapshots(t)
		if len(list) != len(known) {
			t.Fatalf("%d snapshots are listed, %d were made", len(list), len(known))
		}
		for _, s := range list {
			if known[s.ID] == nil {
				t.Fatalf("unexpected snapshot %s", s.ID)
			}
			w.restoreAndCompare(t, s.ID, known[s.ID])
		}
	}
	w.tempsGetCleaned(t)
	w.reportHomeTemps(t)
}

// ---- prune ----

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	if err := os.RemoveAll(to); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
}

func killPrune(t *testing.T) {
	w := newKillWorld(t)
	rng := newRNG()
	for i := range 150 {
		writeRandom(t, filepath.Join(w.src, fmt.Sprintf("f%03d.bin", i)), 150<<10+rand.IntN(200<<10), rng)
	}
	w.setup(t, smallPack)
	known := map[string]manifest{}
	for range 2 {
		known[w.backup(t).Result.ID] = readManifest(t, w.src)
		for i := range 150 { // leaves most packs mostly unused
			if i%4 != 0 {
				os.Remove(filepath.Join(w.src, fmt.Sprintf("f%03d.bin", i)))
			}
		}
		writeRandom(t, filepath.Join(w.src, "extra", fmt.Sprintf("%d.bin", rand.Uint32())), 3<<20, rng)
	}
	newest := w.backup(t).Result.ID
	known[newest] = readManifest(t, w.src)
	for _, f := range []string{"within_ns=0s", "daily=0", "weekly=0", "monthly=0", "yearly=0", "last=1"} {
		k, v, _ := strings.Cut(f, "=")
		w.ok(t, "config", "set", "retention."+k, v)
	}
	// So many deleted files raise the alarm, which would stop the prune.
	os.Remove(filepath.Join(w.home, "state.json"))
	os.Remove(filepath.Join(w.home, "state.json.bak"))

	homeT, destT := filepath.Join(w.root, "home.template"), filepath.Join(w.root, "dest.template")
	copyTree(t, w.home, homeT)
	copyTree(t, w.dest, destT)
	base := scanDest(w.dest)

	points := []struct {
		name  string
		when  func(s destState) bool
		delay time.Duration
	}{
		{"lock", func(s destState) bool { return s.locks > 0 }, 5 * time.Millisecond},
		{"forgot", func(s destState) bool { return s.snapshots < base.snapshots }, 2 * time.Millisecond},
		{"repacking", func(s destState) bool { return s.data > base.data }, 0},
		{"repacked", func(s destState) bool { return s.data >= base.data+4 }, 2 * time.Millisecond},
		{"newindex", func(s destState) bool { return s.index > base.index }, time.Millisecond},
		{"trash", func(s destState) bool { return s.trash > 0 }, 0},
		{"oldindexgone", func(s destState) bool {
			for n := range base.indexNames {
				if !s.indexNames[n] {
					return true
				}
			}
			return false
		}, 0},
	}
	for _, c := range points {
		copyTree(t, homeT, w.home)
		copyTree(t, destT, w.dest)
		if !w.killAt(t, func() bool { return c.when(scanDest(w.dest)) }, jitter(c.delay), "prune") {
			tally(killTally.missed, "prune/"+c.name)
		} else {
			tally(killTally.hit, "prune: "+c.name)
			s := scanDest(w.dest)
			t.Logf("%s: killed with %d data (was %d), %d index (was %d), %d trash, %d snapshots (was %d), %d locks",
				c.name, s.data, base.data, s.index, base.index, s.trash, s.snapshots, base.snapshots, s.locks)
		}
		w.stateValid(t)
		verify := func(when string) {
			list := w.snapshots(t)
			found := false
			for _, s := range list {
				found = found || s.ID == newest
				w.restoreAndCompare(t, s.ID, known[s.ID])
			}
			if !found {
				t.Fatalf("%s %s: the newest snapshot, which retention keeps, is gone", c.name, when)
			}
		}
		verify("right after the kill")
		r := w.ok(t, "prune", "--json") // without any unlocking
		j := decode[struct {
			State  string           `json:"state"`
			Result repo.PruneResult `json:"result"`
		}](t, r)
		if j.State != app.JobDone {
			t.Fatalf("prune after the kill: %s", r.out)
		}
		w.noRunningJobs(t)
		w.checkAll(t)
		verify("after the next prune")
		if s := scanDest(w.dest); s.locks != 0 {
			t.Errorf("%s: %d locks left", c.name, s.locks)
		}
		w.tempsGetCleaned(t)
	}
	// Without a kill, to show that the dataset gave prune real work.
	copyTree(t, homeT, w.home)
	copyTree(t, destT, w.dest)
	t.Logf("an undisturbed prune: %s", strings.Join(strings.Fields(w.ok(t, "prune").out), " "))
	after := scanDest(w.dest)
	if after.trash == 0 || after.data <= base.data {
		t.Errorf("prune moved nothing to the trash or repacked nothing; the kill points are useless")
	}
}

// ---- restore ----

func partials(dir string) (names []string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), killPartial) {
			names = append(names, p)
		}
		return nil
	})
	return names
}

// finals reads what is under its final name, which leaves out partial files.
func finals(t *testing.T, dir string) manifest {
	t.Helper()
	m := manifest{}
	if _, err := os.Stat(dir); err != nil {
		return m
	}
	for p, h := range readManifest(t, dir) {
		if !strings.Contains(p, killPartial) {
			m[p] = h
		}
	}
	return m
}

func killRestore(t *testing.T) {
	w := newKillWorld(t)
	fill(t, w.src, 250, 300<<10, 4, 8<<20)
	past := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	dirs := []string{"large", "d00", "d05", "d10"}
	for _, d := range dirs {
		if err := os.Chtimes(filepath.Join(w.src, d), past, past); err != nil {
			t.Fatal(err)
		}
	}
	w.setup(t, 0)
	w.backup(t)
	want := readManifest(t, w.src)

	var leftover, wrongTimes []string
	points := []struct {
		name  string
		files int // finished files to wait for; 0: the first partial file
		delay time.Duration
	}{
		{"firstpartial", 0, 5 * time.Millisecond},
		{"1file", 1, 2 * time.Millisecond},
		{"some", 60, 5 * time.Millisecond},
		{"most", 200, 2 * time.Millisecond},
	}
	for _, c := range points {
		target := filepath.Join(w.root, "restore-"+c.name)
		got := restoredDir(target, w.src)
		when := func() bool {
			done, part := 0, 0
			filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if strings.HasPrefix(d.Name(), killPartial) {
						part++
					} else {
						done++
					}
				}
				return nil
			})
			return c.files == 0 && part+done > 0 || c.files > 0 && done >= c.files
		}
		if !w.killAt(t, when, jitter(c.delay), "restore", "--to", target, w.src) {
			tally(killTally.missed, "restore/"+c.name)
		} else {
			tally(killTally.hit, "restore: "+c.name)
		}
		now := finals(t, got)
		for p, h := range now {
			if want[p] != h {
				t.Errorf("%s: %s is under its final name with wrong content right after the kill", c.name, p)
			}
		}
		t.Logf("%s: killed with %d of %d files finished and %d partial files", c.name, len(now), len(want), len(partials(target)))
		w.stateValid(t)
		w.ok(t, "restore", "--to", target, w.src)
		w.noRunningJobs(t)
		sameFiles(t, c.name+": restore run again", finals(t, got), want)
		leftover = append(leftover, partials(target)...)
		for _, d := range dirs {
			if fi, err := os.Stat(filepath.Join(got, d)); err != nil || !fi.ModTime().Equal(past) {
				wrongTimes = append(wrongTimes, c.name+"/"+d)
			}
		}
		os.RemoveAll(target)
	}

	// In place, over files that differ: each has the old or the new content.
	rng := newRNG()
	for _, c := range []struct {
		name  string
		files int // replaced files to wait for
	}{{"inplace-early", 1}, {"inplace-late", 150}} {
		// Other content everywhere, dated an hour ahead: a file that was put back
		// has its old date again.
		marker := time.Now().Add(time.Hour).Truncate(time.Second)
		for p := range want {
			f := filepath.Join(w.src, filepath.FromSlash(p))
			writeRandom(t, f, 1+rand.IntN(100<<10), rng)
			if err := os.Chtimes(f, marker, marker); err != nil {
				t.Fatal(err)
			}
		}
		old := finals(t, w.src)
		when := func() bool {
			n := 0
			for p := range want {
				fi, err := os.Stat(filepath.Join(w.src, filepath.FromSlash(p)))
				if err == nil && !fi.ModTime().Equal(marker) {
					n++
				}
			}
			return n >= c.files
		}
		args := []string{"restore", "--in-place", "--overwrite", "changed", "--yes", w.src}
		if !w.killAt(t, when, jitter(2*time.Millisecond), args...) {
			tally(killTally.missed, "restore/"+c.name)
		} else {
			tally(killTally.hit, "restore: "+c.name)
		}
		restored := 0
		for p, h := range finals(t, w.src) {
			switch h {
			case want[p]:
				restored++
			case old[p]:
			default:
				t.Errorf("%s: %s is neither what it was nor what was backed up, right after the kill", c.name, p)
			}
		}
		t.Logf("%s: killed with %d of %d files replaced and %d partial files in the source folder", c.name, restored, len(want), len(partials(w.src)))
		w.stateValid(t)
		w.ok(t, args...)
		sameFiles(t, c.name+": restore run again", finals(t, w.src), want)
		leftover = append(leftover, partials(w.src)...)
	}

	stray := len(partials(w.src))
	j := w.backup(t)
	w.checkAll(t)
	if stray > 0 {
		t.Logf("the next backup stored %d files, %d of them partial files of killed restores", j.Result.Stats.Files, stray)
	}
	t.Run("leftovers", func(t *testing.T) {
		if len(leftover) > 0 {
			t.Errorf("%d %s* files of killed restores stay after the restore was run again", len(leftover), killPartial)
		}
	})
	t.Run("folder-times", func(t *testing.T) {
		if len(wrongTimes) > 0 {
			t.Errorf("a restore that is run again leaves the times of the folders it made wrong: %v", wrongTimes)
		}
	})
}

// ---- the background service ----

type killService struct {
	cmd    *exec.Cmd
	exited chan struct{}
	svc    *service
	log    *bytes.Buffer
}

func (w *killWorld) serve(t *testing.T) *killService {
	t.Helper()
	s := &killService{cmd: w.command("serve", "--addr", "127.0.0.1:0"), exited: make(chan struct{}), log: &bytes.Buffer{}}
	s.cmd.Stdout, s.cmd.Stderr = s.log, s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { s.cmd.Wait(); close(s.exited) }()
	t.Cleanup(s.kill)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if svc := findService(context.Background(), w.home); svc != nil && svc.PID == s.cmd.Process.Pid {
			if _, err := svc.status(context.Background()); err == nil {
				s.svc = svc
				return s
			}
		}
		select {
		case <-s.exited:
			t.Fatalf("the service ended: %s", s.log.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the service did not start")
		}
	}
}

func (s *killService) kill() {
	s.cmd.Process.Kill()
	<-s.exited
}

func (s *killService) job(t *testing.T, id string) app.Job {
	t.Helper()
	var j app.Job
	if err := s.svc.call(context.Background(), http.MethodGet, "/api/jobs/"+id, &j); err != nil {
		t.Fatal(err)
	}
	return j
}

func (s *killService) startBackup(t *testing.T) app.Job {
	t.Helper()
	var j app.Job
	if err := s.svc.call(context.Background(), http.MethodPost, "/api/backup", &j); err != nil {
		t.Fatal(err)
	}
	return j
}

func killServe(t *testing.T) {
	w := newKillWorld(t)
	fill(t, w.src, 200, 400<<10, 3, 8<<20)
	w.setup(t, smallPack)
	want := readManifest(t, w.src)
	s := w.serve(t)
	for i, c := range []struct {
		name string
		when func(s destState) bool
	}{
		{"reading", func(s destState) bool { return s.locks > 0 }},
		{"uploading", func(s destState) bool { return s.data >= 10 }},
		{"indexed", func(s destState) bool { return s.index >= 1 }},
	} {
		if i > 0 {
			// New content, or there would be nothing to upload.
			fill(t, filepath.Join(w.src, c.name), 80, 900<<10, 0, 0)
			want = readManifest(t, w.src)
		}
		before := scanDest(w.dest)
		job := s.startBackup(t)
		when := func() bool {
			now := scanDest(w.dest)
			now.data -= before.data
			now.index -= before.index
			return c.when(now)
		}
		for deadline := time.Now().Add(killWaitLimit); !when() && time.Now().Before(deadline); time.Sleep(killPollPeriod) {
		}
		running := s.job(t, job.ID).State == app.JobRunning
		s.kill()
		if running {
			tally(killTally.hit, "service: "+c.name)
		} else {
			tally(killTally.missed, "serve/"+c.name)
		}
		// Before a new one starts, the files and the command line cope already.
		w.stateValid(t)
		s = w.serve(t)
		got := s.job(t, job.ID)
		if running && (got.State != app.JobFailed || !strings.HasPrefix(got.Summary, "Interrupted")) {
			// It may have finished between asking and the kill.
			if got.State != app.JobDone {
				t.Errorf("%s: the killed job is shown as %q (%q)", c.name, got.State, got.Summary)
			}
		}
		st, err := s.svc.status(context.Background())
		if err != nil || st.Running != nil {
			t.Fatalf("%s: the new service shows a running job: %+v %v", c.name, st.Running, err)
		}
		next := s.startBackup(t)
		for deadline := time.Now().Add(killWaitLimit); ; time.Sleep(50 * time.Millisecond) {
			if j := s.job(t, next.ID); j.State == app.JobDone {
				break
			} else if j.State != app.JobRunning || time.Now().After(deadline) {
				t.Fatalf("%s: the backup of the new service: %s %s", c.name, j.State, j.Error)
			}
		}
		w.noRunningJobs(t)
		w.checkAll(t)
		list := w.snapshots(t)
		w.restoreAndCompare(t, list[0].ID, want)
	}
	s.kill()
	for _, sn := range w.snapshots(t)[1:] {
		// Older ones hold a part of what is there now, with the same content.
		target := filepath.Join(w.root, "old-"+shortID(sn.ID))
		w.ok(t, "restore", "--snapshot", sn.ID, "--to", target, w.src)
		got := readManifest(t, restoredDir(target, w.src))
		if int64(len(got)) != sn.Stats.Files {
			t.Errorf("snapshot %s: %d files restored of %d", shortID(sn.ID), len(got), sn.Stats.Files)
		}
		for p, h := range got {
			if want[p] != h {
				t.Errorf("snapshot %s: %s differs", shortID(sn.ID), p)
			}
		}
		os.RemoveAll(target)
	}
	w.tempsGetCleaned(t)
	w.reportHomeTemps(t)
}
