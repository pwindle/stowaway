package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"

	"stowaway/internal/crypto"
	"stowaway/internal/repo"
	"stowaway/internal/update"
)

// The program under test is this one: it answers "stop --json".
func init() {
	if len(os.Args) > 1 && os.Args[1] == "stop" {
		os.Stdout.WriteString(`{"stopped":true}`)
		os.Exit(0)
	}
}

func TestInstall(t *testing.T) {
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir()) // shortcuts have the long form of names such as RUNNER~1
	if err != nil {
		t.Fatal(err)
	}
	base := `Software\StowawayTest-` + crypto.RandomHex(8) // never the real entries
	for _, k := range []string{base, base + `\Run`} {
		if _, _, err := registry.CreateKey(registry.CURRENT_USER, k, registry.ALL_ACCESS); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		registry.DeleteKey(registry.CURRENT_USER, base+`\Run`)
		registry.DeleteKey(registry.CURRENT_USER, base+`\Uninstall`)
		registry.DeleteKey(registry.CURRENT_USER, base)
	}()
	p := Place{Dir: filepath.Join(root, "Prögrams", "Stowaway"), Shortcut: filepath.Join(root, "menu", "Stowaway.lnk"), Key: base + `\Uninstall`, RunKey: base + `\Run`}
	files := map[string][]byte{update.Program: self, update.Launcher: []byte("launcher")}
	for range 2 { // again over itself
		if was, err := Install(p, files); err != nil || !was {
			t.Fatal(was, err)
		}
	}
	// Windows itself has to understand the shortcut.
	cmd := exec.Command("powershell", "-NoProfile", "-Command",
		`[Console]::OutputEncoding=[Text.Encoding]::UTF8; $s=(New-Object -ComObject WScript.Shell).CreateShortcut($env:LNK); $s.TargetPath+'|'+$s.Arguments`)
	cmd.Env = append(os.Environ(), "LNK="+p.Shortcut)
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != filepath.Join(p.Dir, update.Launcher)+"|ui" {
		t.Errorf("shortcut: %q %v", out, err)
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, p.Key, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	k.SetStringValue("DisplayVersion", "0.0.1")
	refresh(p.Key, root) // another folder
	if v, _, _ := k.GetStringValue("DisplayVersion"); v != "0.0.1" {
		t.Error("changed the entry of another copy")
	}
	refresh(p.Key, p.Dir)
	if v, _, _ := k.GetStringValue("DisplayVersion"); v != repo.Version {
		t.Error("version", v)
	}
	k.Close()

	run, _ := registry.OpenKey(registry.CURRENT_USER, p.RunKey, registry.ALL_ACCESS)
	defer run.Close()
	run.SetStringValue(runValue, `"C:\elsewhere\stowaway-open.exe" serve --background`)
	theirs := filepath.Join(p.Dir, "notes.txt")
	os.WriteFile(theirs, nil, 0o600)
	if err := Uninstall(p); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run.GetStringValue(runValue); err != nil {
		t.Error("removed the sign-in entry of another copy")
	}
	if left, _ := os.ReadDir(p.Dir); len(left) != 1 {
		t.Error("left:", left)
	}
	os.Remove(theirs)
	if _, err := Install(p, files); err != nil {
		t.Fatal(err)
	}
	run.SetStringValue(runValue, `"`+filepath.Join(p.Dir, update.Launcher)+`" serve --background`)
	if err := Uninstall(p); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run.GetStringValue(runValue); err == nil {
		t.Error("it would still start at sign-in")
	}
	for _, gone := range []string{p.Dir, p.Shortcut} {
		if _, err := os.Stat(gone); err == nil {
			t.Error(gone, "is still there")
		}
	}
	if _, err := registry.OpenKey(registry.CURRENT_USER, p.Key, registry.QUERY_VALUE); err == nil {
		t.Error("it is still in the list of programs")
	}
}
