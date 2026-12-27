package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// others lists the permissions of path that name anybody but the current user,
// the system, and administrators.
func others(t *testing.T, path string) (out []string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	_, aces, _ := strings.Cut(sd.String(), "(")
	for _, ace := range strings.Split(aces, "(") {
		who := ace[strings.LastIndex(ace, ";")+1:]
		who = strings.TrimSuffix(who, ")")
		if who != me.User.Sid.String() && who != "SY" && who != "BA" && who != "LA" {
			out = append(out, ace)
		}
	}
	return out
}

// shared makes a folder that lets every user of the computer read and add
// files, as below C:\ProgramData or on a second drive.
func shared(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err == nil {
		err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFilesArePrivateOnWindows(t *testing.T) {
	check := func(home string, names ...string) {
		t.Helper()
		for _, name := range names {
			if o := others(t, filepath.Join(home, name)); len(o) > 0 {
				t.Errorf("%s is open to others: %v", name, o)
			}
		}
	}
	// A folder the user made keeps its permissions, but not the files in it.
	home := shared(t)
	if len(others(t, home)) == 0 {
		t.Fatal("the test folder is not shared")
	}
	a := newApp(t, home)
	configure(t, a, nil)
	a.updateState(func(s *state) { s.Failures = 1 })
	check(home, configFile, secretsFile, stateFile)
	if len(others(t, home)) == 0 {
		t.Error("the permissions of the user's own folder were changed")
	}

	// A folder Stowaway makes is private with everything in it. Otherwise
	// another user could put an api-token there before the service does.
	home = filepath.Join(shared(t), "sub", "home")
	configure(t, newApp(t, home), nil)
	if err := os.WriteFile(filepath.Join(home, "any"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check(home, ".", configFile, secretsFile, "any")

	old := filepath.Join(shared(t), "old")
	write(t, old, []byte("x"))
	if len(others(t, old)) == 0 {
		t.Fatal("the test file is not shared")
	}
	if err := MakePrivate(old); err != nil {
		t.Fatal(err)
	}
	check(old, "")
	if b, err := os.ReadFile(old); err != nil || string(b) != "x" {
		t.Error("the file cannot be read any more:", err)
	}
}
