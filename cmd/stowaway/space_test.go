package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"stowaway/internal/app"
	"stowaway/internal/repo"
)

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// testHome sets up a fresh computer and returns a folder to back up.
func testHome(t *testing.T) (src string, setup []string) {
	t.Setenv("STOWAWAY_HOME", t.TempDir())
	t.Setenv("CLI_TEST_PASS", "correct horse battery staple")
	t.Setenv("ProgramData", t.TempDir())
	src = t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), "hello")
	writeFile(t, filepath.Join(src, "node_modules", "x.js"), "code")
	return src, []string{"setup", "--non-interactive", "--type", "local", "--param", "path=" + filepath.Join(t.TempDir(), "dest"),
		"--passphrase", "env:CLI_TEST_PASS", "--recovery-key-file", filepath.Join(t.TempDir(), "key"), "--schedule", "manual"}
}

func TestSpace(t *testing.T) {
	src, setup := testHome(t)
	r := must(t, exitOK, "space", src)
	for _, want := range []string{"9 B in 2 files", "build", "setup --exclude group:ID"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("%q is missing:\n%s", want, r.out)
		}
	}
	must(t, exitUsage, "space", "--leave-out", "nothing")
	must(t, exitUsage, "space", "--leave-out", "games:*")
	must(t, exitError, "space", "--leave-out", "build") // not set up
	must(t, exitOK, append(setup, "--source", src)...)
	must(t, exitOK, "space", "--leave-out", "build")
	u := decode[repo.Usage](t, must(t, exitOK, "space", "--leave-out", "build", "--json"))
	if u.Files != 1 {
		t.Errorf("%d files", u.Files)
	}
	if got := must(t, exitOK, "config", "get", "excludes").out; strings.Count(got, "group:build") != 1 {
		t.Error(got)
	}
}

func TestTrimUndeleteKeep(t *testing.T) {
	src, setup := testHome(t)
	big := filepath.Join(src, "big.iso")
	writeFile(t, big, strings.Repeat("0123456789", 1000))
	must(t, exitOK, append(setup, "--source", src)...)
	must(t, exitOK, "backup")
	writeFile(t, big, strings.Repeat("9876543210", 1000))
	must(t, exitOK, "backup")
	if r := must(t, exitOK, "space", "--history"); !strings.Contains(r.out, "big.iso") {
		t.Error(r.out)
	}
	must(t, exitUsage, "space", "--history", src)

	must(t, exitUsage, "trim", "*.iso") // nobody to ask
	must(t, exitUsage, "trim", "--dry-run", "!*.iso")
	must(t, exitUsage, "trim", "--dry-run") // nothing is left out
	if r := must(t, exitOK, "trim", "--dry-run", "*.iso"); !strings.Contains(r.out, "2 backups hold something of it, up to 1 file") {
		t.Error(r.out)
	}
	if r := must(t, exitOK, "trim", "--yes", "*.iso"); !strings.Contains(r.out+r.err, "2 old backups") {
		t.Error(r.out, r.err)
	}
	if r := must(t, exitOK, "find", "*.iso"); strings.Contains(r.out, "big.iso") {
		t.Error(r.out)
	}
	if r := must(t, exitOK, "trim", "--dry-run", "*.iso"); !strings.Contains(r.out, "nothing of it") {
		t.Error(r.out)
	}

	removed := decode[[]repo.Removed](t, must(t, exitOK, "snapshots", "--deleted", "--json"))
	if len(removed) != 2 {
		t.Fatalf("%+v", removed)
	}
	must(t, exitUsage, "undelete")
	must(t, exitError, "undelete", "ffffffffffff")
	must(t, exitOK, "undelete", removed[0].Snapshot.ID[:12])
	if r := must(t, exitOK, "find", "*.iso"); !strings.Contains(r.out, "big.iso") {
		t.Error(r.out)
	}
	list := decode[[]repo.Snapshot](t, must(t, exitOK, "snapshots", "--json"))
	if len(list) != 2 || !list[0].Pinned || list[1].Pinned {
		t.Fatalf("%+v", list)
	}
	must(t, exitOK, "keep", list[1].ID[:12])
	must(t, exitOK, "keep", "--off", list[0].ID[:12])
	list = decode[[]repo.Snapshot](t, must(t, exitOK, "snapshots", "--json"))
	if list[0].Pinned || !list[1].Pinned {
		t.Errorf("%+v", list)
	}
	must(t, exitError, "keep", "ffffffffffff")
}

func TestCopyCommands(t *testing.T) {
	src, setup := testHome(t)
	first := filepath.Join(t.TempDir(), "stick")
	r := must(t, exitOK, append(setup, "--source", src, "--history", "month", "--copy-to", first, "--json")...)
	if out := decode[setupOutput](t, r); out.Copy != "stick" {
		t.Errorf("setup: %+v", out)
	}
	if got := must(t, exitOK, "config", "get", "retention").out; strings.Contains(got, `"weekly": 52`) {
		t.Error(got)
	}
	if r := must(t, exitOK, "backup"); !strings.Contains(r.err, `Second copy: "stick" is up to date`) {
		t.Error(r.err)
	}
	away := first + "-away"
	if err := os.Rename(first, away); err != nil {
		t.Fatal(err)
	}
	if r := must(t, exitOK, "backup"); strings.Contains(r.err, "Second copy") {
		t.Error("a drive that is not connected is normal:", r.err)
	}
	if err := os.Rename(away, first); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(t.TempDir(), "stick")
	must(t, exitOK, "copy", "add", second)
	must(t, exitOK, "copy", "sync")
	list := decode[[]copyOutput](t, must(t, exitOK, "copy", "--json"))
	if len(list) != 2 || list[1].Name != "stick-2" || list[1].Path != second || !list[1].Current {
		t.Fatalf("%+v", list)
	}
	if r := must(t, exitOK, "status"); !strings.Contains(r.out, "stick-2        up to date") {
		t.Error(r.out)
	}
	restored := t.TempDir()
	must(t, exitOK, "restore", "/", "--from-copy", "stick-2", "--to", restored)
	must(t, exitError, "restore", "/", "--from-copy", "nope", "--to", t.TempDir())
	must(t, exitUsage, "config", "set", "history", "nope")
	must(t, exitOK, "config", "set", "history", "forever")
	if got := must(t, exitOK, "config", "get", "retention").out; strings.Contains(got, "within") {
		t.Error(got)
	}
	must(t, exitOK, "copy", "sync", "stick", "--verify")
	if r := must(t, exitOK, "copy", "remove", "stick"); !strings.Contains(r.err, "Nothing is deleted") {
		t.Error(r.err)
	}
	if _, err := os.Stat(filepath.Join(first, "config")); err != nil {
		t.Error(err)
	}
	for _, args := range [][]string{{"copy", "add"}, {"copy", "nope"}, {"copy", "remove"}, {"copy", "list", "--verify"},
		{"copy", "add", "x", "--type", "local"}} {
		must(t, exitUsage, args...)
	}
}

func TestCopyNames(t *testing.T) {
	dir := t.TempDir()
	for path, want := range map[string]string{
		filepath.Join(dir, "stowaway-copy"): "stowaway-copy",
		filepath.Join(dir, "_my (copy)"):    "my -copy-",
		filepath.Join(dir, "taken"):         "taken-2",
	} {
		if got := copyName(path, []string{"taken"}); got != want {
			t.Errorf("copyName(%q) = %q, want %q", path, got, want)
		}
	}
	if runtime.GOOS == "windows" {
		if got := copyName(`E:\`, nil); got != "drive-E" {
			t.Error(got)
		}
	}
}

func TestHistoryChoices(t *testing.T) {
	must(t, exitUsage, "providers", "--history", "often")
	must(t, exitUsage, "setup", "--non-interactive", "--history", "often")
	must(t, exitUsage, "setup", "--non-interactive", "--from-backblaze", "--source", "x")
	if r := must(t, exitOK, "providers", "--size", "1TB", "--history", "long"); !strings.Contains(r.out, "Includes 50% more") || !strings.Contains(r.out, "1.5 TB") {
		t.Error(r.out)
	}
	h, err := historyChoice("")
	if err != nil || h.ID != app.DefaultHistory || withHistory(100, h) != 100+int64(h.ExtraPercent) {
		t.Error(h, err)
	}
}

func TestBackblaze(t *testing.T) {
	src, setup := testHome(t)
	if r := must(t, exitError, "backblaze"); !strings.Contains(r.err, "was not found") {
		t.Error(r.err)
	}
	if runtime.GOOS != "windows" {
		return
	}
	if r := must(t, exitError, "import"); !strings.Contains(r.err, "Duplicati") {
		t.Error(r.err)
	}
	must(t, exitUsage, "import", "nonsense")
	must(t, exitError, "import", "duplicati")
	fh := filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "Windows", "FileHistory", "Configuration", "Config1.xml")
	writeFile(t, fh, `<DataProtectionUserConfig><UserFolder>`+src+`</UserFolder></DataProtectionUserConfig>`)
	if r := must(t, exitOK, "import"); !strings.Contains(r.out, "File History backs up: "+src) {
		t.Error(r.out)
	}
	if r := must(t, exitError, "import", "file-history", "--history"); !strings.Contains(r.err, "not connected") {
		t.Error(r.err)
	}
	if err := os.Remove(fh); err != nil {
		t.Fatal(err)
	}
	drive := src[:2] + `\`
	bz := filepath.Join(os.Getenv("ProgramData"), "Backblaze", "bzdata")
	writeFile(t, filepath.Join(bz, "bzinfo.xml"), `<bzinfo><globalexcludes excludefiletypes="iso" />`+
		`<hard_drives_to_backup><bzvolume mountPointPath="`+drive+`" /></hard_drives_to_backup></bzinfo>`)
	if r := must(t, exitError, "backblaze", "--history"); !strings.Contains(r.err, "no upload logs") {
		t.Error(r.err)
	}
	writeFile(t, filepath.Join(bz, "bzbackup", "bzdatacenter", "bz_done_20260101_0.dat"),
		"5\t+\t---\t20260101000000\tx\tu--\t0000000000000001\tk0_n00000\thash\t-\t-\t-\t1234\t"+drive+"a\\b.txt\n")
	if r := must(t, exitOK, "backblaze", "--history"); !strings.Contains(r.out, "1.2 kB") || !strings.Contains(r.out, "at most") {
		t.Error(r.out)
	}
	must(t, exitError, "backblaze", "--apply", "--yes") // not set up
	must(t, exitOK, append(setup, "--source", src, "--exclude", "*.iso")...)
	must(t, exitUsage, "backblaze", "--apply") // cannot ask
	out := decode[importOutput](t, must(t, exitOK, "backblaze", "--apply", "--yes", "--json"))
	if !out.Applied || !slices.Equal(out.Sources, []string{strings.ToUpper(drive)}) {
		t.Errorf("%+v", out)
	}
	cfg := decode[app.Config](t, must(t, exitOK, "config", "show"))
	if !slices.Equal(cfg.Sources, out.Sources) || !slices.Equal(cfg.Excludes, []string{"*.iso"}) {
		t.Errorf("%q %q", cfg.Sources, cfg.Excludes)
	}
}
