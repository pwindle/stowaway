package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/pricing"
	"stowaway/internal/repo"
	"stowaway/internal/storage"
)

// Tests never touch the real configuration or keychain.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "stowaway-cli-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("STOWAWAY_TRAY", "off")
	os.Setenv("STOWAWAY_HOME", dir)
	os.Setenv("STOWAWAY_SECRETS", "file")
	for _, name := range []string{"ProgramData", "LOCALAPPDATA", "XDG_CONFIG_HOME", "DUPLICATI_HOME"} {
		os.Setenv(name, dir) // never the real settings of other backup programs
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type result struct {
	code     int
	out, err string
}

func runCLI(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	var out, errw bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader(stdin), &out, &errw)
	code := c.run(args)
	return result{code, out.String(), errw.String()}
}

func TestSnapshotPath(t *testing.T) {
	tests := []struct {
		windows        bool
		arg, cwd, want string
	}{
		{true, `C:\Users\me\x`, `D:\w`, "/C/Users/me/x"},
		{true, `c:/Users/me/`, `D:\w`, "/C/Users/me"},
		{true, `C:`, `D:\w`, "/C"},
		{true, `C:\`, `D:\w`, "/C"},
		{true, `/C/Users/me`, `D:\w`, "/C/Users/me"},
		{true, `/`, `D:\w`, "/"},
		{true, ``, `D:\w`, "/"},
		{true, `x`, `C:\Users\me`, "/C/Users/me/x"},
		{true, `..\other`, `C:\Users\me`, "/C/Users/other"},
		{true, `.`, `C:\Users\me`, "/C/Users/me"},
		{true, `\Temp\a`, `D:\w\z`, "/D/Temp/a"},
		{true, `\\nas\share\a`, `C:\`, "/UNC/nas/share/a"},
		{true, `\b`, `\\nas\share\a`, "/UNC/nas/share/b"},
		{true, `b`, `\\nas\share`, "/UNC/nas/share/b"},
		{false, `/home/me`, "/tmp", "/home/me"},
		{false, `docs/a`, "/home/me", "/home/me/docs/a"},
		{false, `../x`, "/home/me", "/home/x"},
		{false, `a\b`, "/h", `/h/a\b`},
		{false, ``, "/h", "/"},
	}
	for _, tt := range tests {
		got, err := snapshotPath(tt.arg, tt.cwd, tt.windows)
		if err != nil || got != tt.want {
			t.Errorf("snapshotPath(%q, %q, %v) = %q, %v; want %q", tt.arg, tt.cwd, tt.windows, got, err, tt.want)
		}
	}
	// The engine must agree about native paths on this system.
	here := t.TempDir()
	want, err := repo.SnapshotPath(here)
	if got, gerr := snapshotPath(here, "", runtime.GOOS == "windows"); err != nil || gerr != nil || got != want {
		t.Errorf("engine says %q (%v), CLI says %q (%v)", want, err, got, gerr)
	}
	if _, err := snapshotPath(`C:notes.txt`, `C:\`, true); err == nil {
		t.Error("drive-relative path accepted")
	}
}

func TestSizes(t *testing.T) {
	for in, want := range map[string]int64{
		"2TB": 2e12, "1.5 tb": 15e11, "500GB": 5e11, "256MB": 256e6, "4kB": 4000,
		"1KiB": 1024, "256MiB": 256 << 20, "1TiB": 1 << 40, "10B": 10, "0": 0,
	} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "12", "GB", "-1GB", "1XB", "1e400TB", "99999999PB"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
	for in, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1 kB", 1500000: "1.5 MB", 999999: "1 MB", 2e12: "2 TB"} {
		if got := formatSize(in); got != want {
			t.Errorf("formatSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestFlagsAfterPositionals(t *testing.T) {
	f := &flags{FlagSet: flag.NewFlagSet("x", flag.ContinueOnError), c: newCLI(context.Background(), strings.NewReader(""), io.Discard, io.Discard)}
	f.SetOutput(io.Discard)
	to := f.String("to", "", "")
	dry := f.Bool("dry-run", false, "")
	pos, err := f.parse([]string{"a", "--to", "d", "b", "--dry-run", "--", "--to", "-c"})
	if err != nil || *to != "d" || !*dry || !slices.Equal(pos, []string{"a", "b", "--to", "-c"}) {
		t.Errorf("pos=%q to=%q dry=%v err=%v", pos, *to, *dry, err)
	}
}

func TestEveryCommandHasHelpWithExample(t *testing.T) {
	for _, cmd := range commands {
		r := runCLI(t, "", cmd.name, "-h")
		if r.code != exitOK || !strings.Contains(r.out, "Example:\n  stowaway "+cmd.name) || !strings.Contains(r.out, "Exit codes:") {
			t.Errorf("%s -h: code %d\n%s%s", cmd.name, r.code, r.out, r.err)
		}
		// The example must at least parse as far as the command's own flags.
		if !strings.HasPrefix(cmd.example, "stowaway "+cmd.name) {
			t.Errorf("%s: example %q", cmd.name, cmd.example)
		}
	}
}

func TestUsageExitCodes(t *testing.T) {
	for _, args := range [][]string{
		{}, {"nonsense"}, {"backup", "--nope"}, {"backup", "extra"}, {"restore"}, {"restore", "x", "--to", "a", "--in-place"},
		{"restore", "x", "--overwrite", "sometimes"}, {"restore", "x", "--in-place", "--overwrite", "always"},
		{"ls", "a", "b", "c"}, {"find"}, {"diff", "one"}, {"keys", "remove"}, {"config", "set", "a"},
		{"providers", "--size", "12"}, {"providers", "--split", "2"}, {"autostart", "maybe"},
		{"check", "--sample", "lots"}, {"move"}, {"setup", "--non-interactive", "--schedule", "often"},
	} {
		if r := runCLI(t, "", args...); r.code != exitUsage || r.out != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q", args, r.code, r.out, r.err)
		}
	}
}

func TestExitCodes(t *testing.T) {
	var errw bytes.Buffer
	c := newCLI(context.Background(), strings.NewReader(""), io.Discard, &errw)
	for _, tt := range []struct {
		err  error
		want int
	}{
		{nil, exitOK}, {flag.ErrHelp, exitOK}, {errors.New("x"), exitError}, {usagef("x"), exitUsage},
		{app.ErrBusy, exitBusy}, {&repo.LockedError{Host: "h", PID: 1, Since: time.Now(), Kind: "backup"}, exitBusy},
		{context.Canceled, exitError}, {app.ErrNotConfigured, exitError},
	} {
		if got := c.finish(command{name: "x"}, tt.err); got != tt.want {
			t.Errorf("finish(%v) = %d, want %d", tt.err, got, tt.want)
		}
	}
	for _, tt := range []struct {
		job  app.Job
		want int
	}{
		{app.Job{State: app.JobDone}, exitOK},
		{app.Job{State: app.JobPartial}, exitPartial},
		{app.Job{State: app.JobCancelled}, exitError},
		{app.Job{State: app.JobFailed, Error: "boom"}, exitError},
		{app.Job{State: app.JobFailed, Error: app.ErrBusy.Error()}, exitBusy},
		{app.Job{State: app.JobFailed, Error: (&repo.LockedError{Host: "h"}).Error()}, exitBusy},
		{app.Job{State: app.JobDone, Result: &repo.CheckResult{}}, exitOK},
		{app.Job{State: app.JobFailed, Result: &repo.CheckResult{Problems: []string{"a pack is missing"}}}, exitProblems},
	} {
		for _, asJSON := range []bool{false, true} {
			var out bytes.Buffer
			c.out = &out
			if got := c.finish(command{name: "x"}, c.report(&tt.job, asJSON)); got != tt.want {
				t.Errorf("job %+v: code %d, want %d", tt.job, got, tt.want)
			}
			if asJSON && !json.Valid(out.Bytes()) {
				t.Errorf("job JSON: %q", out.String())
			}
		}
	}
}

func TestEscape(t *testing.T) {
	for in, want := range map[string]string{
		"plain é 文": "plain é 文", "a\x1b[2Jb": `a\x1b[2Jb`, "a\nb\rc\td": `a\nb\rc\td`,
		"x\u202etxt.exe": `x\u202etxt.exe`, "\u009b1m": `\u009b1m`, "bad\xff": `bad\xff`, "\x7f": `\x7f`,
	} {
		if got := escape(in); got != want {
			t.Errorf("escape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTableWidths(t *testing.T) {
	cols := []column{{title: "NAME"}, {title: "PRICE", right: true}, {title: "NOTES", flex: true}}
	rows := [][]string{
		{"b2", "$6.95", strings.Repeat("long note ", 20)},
		{"文件文件", "$100.00", "short\x1b"},
	}
	for _, max := range []int{0, 10, 18, 30, 40, 80, 200} {
		var b bytes.Buffer
		writeTable(&b, cols, rows, max)
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		if len(lines) != 3 || strings.ContainsRune(b.String(), '\x1b') {
			t.Fatalf("width %d:\n%s", max, b.String())
		}
		for _, l := range lines {
			if max > 0 && width(l) > max {
				t.Errorf("width %d: line is %d wide: %q", max, width(l), l)
			}
		}
		if max >= 40 {
			price := width(lines[0][:strings.Index(lines[0], "PRICE")]) + len("PRICE")
			for _, l := range lines[1:] {
				i := strings.Index(l, ".") + 3
				if width(l[:i]) != price {
					t.Errorf("width %d: prices are not aligned:\n%s", max, b.String())
				}
			}
		}
	}
	for _, s := range []string{"", "abc", strings.Repeat("ü文", 30)} {
		for n := range 20 {
			if width(truncate(s, n)) > n || width(shortenPath(s, n)) > n {
				t.Errorf("%q cut to %d is too wide", s, n)
			}
		}
	}
}

func TestProgressNeverWraps(t *testing.T) {
	for _, w := range []int{20, 40, 80, 120} {
		var b bytes.Buffer
		now := time.Unix(0, 0)
		p := &progress{w: &b, tty: true, width: func() int { return w }, now: func() time.Time { now = now.Add(3 * time.Second); return now }}
		for i := range 5 {
			p.update(repo.Progress{Phase: "backing up", FilesDone: int64(i), FilesTotal: 1000, BytesDone: int64(i) * 5e8, BytesTotal: 2e12,
				Current: "/C/Users/me/" + strings.Repeat("文件夹/", i*8) + "\x1b]0;x\a.txt"})
		}
		p.clear()
		for _, l := range strings.Split(b.String(), "\r") {
			if width(l) >= w || strings.ContainsAny(l, "\n\x1b\a") {
				t.Errorf("width %d: %d columns: %q", w, width(l), l)
			}
		}
	}
	var b bytes.Buffer
	now := time.Unix(0, 0)
	p := &progress{w: &b, width: func() int { return 80 }, now: func() time.Time { now = now.Add(time.Second); return now }}
	for range 40 {
		p.update(repo.Progress{Phase: "scanning", FilesDone: 3})
	}
	if n := strings.Count(b.String(), "\n"); n != 3 {
		t.Errorf("plain output has %d lines, want 3:\n%s", n, b.String())
	}
}

func TestProviders(t *testing.T) {
	r := runCLI(t, "", "providers", "--size", "2TB", "--json")
	var out providersOutput
	if r.code != exitOK || json.Unmarshal([]byte(r.out), &out) != nil || out.SizeGB != 2000 || len(out.Ranking) == 0 || len(out.References) == 0 {
		t.Fatalf("code %d: %s%s", r.code, r.out, r.err)
	}
	all := runCLI(t, "", "providers", "--all", "--json")
	var everything providersOutput
	if json.Unmarshal([]byte(all.out), &everything) != nil || len(everything.Ranking) <= len(out.Ranking) {
		t.Error("--all did not add the excluded plans")
	}
	if text := runCLI(t, "", "providers", "--all", "--size", "1TB").out; !regexp.MustCompile(`hippius +Hippius +\$6\.00 .*not chosen by default`).MatchString(text) {
		t.Error("a risky plan needs its price and the reason:", text)
	}
	r = runCLI(t, "", "providers", "--split", "2+1", "--json")
	if r.code != exitOK || json.Unmarshal([]byte(r.out), &out) != nil || out.Split == nil || len(out.Split.Plans) != 3 {
		t.Errorf("split: code %d: %s", r.code, r.err)
	}
	r = runCLI(t, "", "providers")
	for _, want := range []string{"MONTH", "YEAR", "FULL RESTORE", "catalog of", "Backblaze Computer Backup"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("table lacks %q:\n%s", want, r.out)
		}
	}
	for _, args := range [][]string{{"backends"}, {"backends", "--json"}, {"version", "--json"}} {
		r := runCLI(t, "", args...)
		if r.code != exitOK || r.out == "" || slices.Contains(args, "--json") && !json.Valid([]byte(r.out)) {
			t.Errorf("%q: %d %s", args, r.code, r.err)
		}
	}
}

func TestEveryPlanCanBeConfigured(t *testing.T) {
	cat, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cat.Plans {
		if p.Unsupported != "" {
			continue
		}
		typ, ok := storage.Lookup(p.Backend)
		if !ok {
			t.Errorf("%s: no backend %q", p.ID, p.Backend)
			continue
		}
		params := map[string]string{"account_id": "acct", "account_endpoint": "e.example.com", "username": "u1"}
		if p.DefaultRegion == "" && len(p.Regions) > 0 {
			params["region"] = p.Regions[0]
		}
		if missing, err := applyPlan(p, typ, params); err != nil || len(missing) > 0 {
			t.Errorf("%s: missing %v", p.ID, missing)
		}
		address := params[addressField(typ)]
		if p.EndpointTemplate != "" && (address == "" || strings.ContainsAny(address, "{}")) {
			t.Errorf("%s: address %q", p.ID, address)
		}
		for k := range params {
			if !hasField(typ, k) {
				t.Errorf("%s: %q is not a setting of %s", p.ID, k, p.Backend)
			}
		}
	}
}

func TestSecretsNeverOnTheCommandLine(t *testing.T) {
	const secret = "hunter2-very-secret"
	for _, args := range [][]string{
		{"setup", "--non-interactive", "--existing", "--plan", "b2", "--passphrase", secret},
		{"setup", "--non-interactive", "--existing", "--plan", "b2", "--passphrase", "env:CLI_TEST_PASS", "--param", "bucket=b", "--secret", "access_key=" + secret},
		{"setup", "--non-interactive", "--existing", "--plan", "b2", "--passphrase", "env:CLI_TEST_PASS", "--param", "bucket=b", "--param", "secret_key=" + secret},
	} {
		t.Setenv("CLI_TEST_PASS", "a long enough passphrase")
		r := runCLI(t, "", args...)
		if r.code == exitOK || strings.Contains(r.out+r.err, secret) {
			t.Errorf("%q: code %d, output %q", args, r.code, r.out+r.err)
		}
	}
}

func TestParseSchedule(t *testing.T) {
	for _, tt := range []struct {
		mode, at string
		want     app.Schedule
	}{
		{"manual", "", app.Schedule{Mode: "manual"}},
		{"hourly", "", app.Schedule{Mode: "interval", EveryMinutes: 60}},
		{"every:4h", "", app.Schedule{Mode: "interval", EveryMinutes: 240}},
		{"daily", "", app.Schedule{Mode: "daily", At: "02:00"}},
		{"daily", "23:15", app.Schedule{Mode: "daily", At: "23:15"}},
	} {
		if got, err := parseSchedule(tt.mode, tt.at, false); err != nil || got != tt.want {
			t.Errorf("%s %s: %+v, %v", tt.mode, tt.at, got, err)
		}
	}
	for _, bad := range [][2]string{{"weekly", ""}, {"every:1s", ""}, {"daily", "25:00"}} {
		if _, err := parseSchedule(bad[0], bad[1], false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConfigFields(t *testing.T) {
	cfg := app.Config{}
	for key, value := range map[string]string{
		"schedule.at": "03:00", "limits.upload_kbps": "500", "append_only": "true", "monthly_budget_usd": "12.5",
		"excludes": "*.tmp,node_modules", "retention.within_ns": "72h", "retention.daily": "7",
	} {
		v, err := configField(&cfg, key)
		if err == nil {
			err = setValue(v, value)
		}
		if err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	want := app.Config{Schedule: app.Schedule{At: "03:00"}, Limits: app.Limits{UploadKBps: 500}, AppendOnly: true,
		MonthlyBudgetUSD: 12.5, Excludes: []string{"*.tmp", "node_modules"}, Retention: repo.Policy{Within: 72 * time.Hour, Daily: 7}}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v", cfg)
	}
	if _, err := configField(&cfg, "schedule.nope"); err == nil {
		t.Error("unknown setting accepted")
	}
}

func TestNewFolder(t *testing.T) {
	dir := t.TempDir() + "/r"
	if got := newFolder(dir); got != dir {
		t.Error(got)
	}
	os.Mkdir(dir, 0o700)
	if got := newFolder(dir); got != dir+"-2" {
		t.Error(got)
	}
}
