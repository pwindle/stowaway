// Package install puts Stowaway on a Windows computer and takes it off again.
//
// It is for one user and needs no administrator: the programs go to that user's
// own programs folder. That also lets updates replace them without asking.
package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"stowaway/internal/repo"
	"stowaway/internal/update"
	"stowaway/internal/window"
)

const (
	uninstallKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\Stowaway`
	runKey       = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue     = "Stowaway"
)

// Place says where everything goes. Tests use another one.
type Place struct {
	Dir      string // of the programs
	Shortcut string // the entry in the start menu
	Key      string // the entry in the list of installed programs, below HKEY_CURRENT_USER
	RunKey   string // where programs are listed that start at sign-in
}

// Usual is where Stowaway is installed. dir may be "".
func Usual(dir string) (Place, error) {
	p := Place{Dir: dir, Key: uninstallKey, RunKey: runKey}
	if dir == "" {
		programs, err := windows.KnownFolderPath(windows.FOLDERID_UserProgramFiles, windows.KF_FLAG_DEFAULT)
		if err != nil {
			return p, err
		}
		p.Dir = filepath.Join(programs, "Stowaway")
	}
	menu, err := windows.KnownFolderPath(windows.FOLDERID_Programs, windows.KF_FLAG_DEFAULT)
	p.Shortcut = filepath.Join(menu, "Stowaway.lnk")
	return p, err
}

// Install puts files there, replacing an earlier version. running says whether
// the service was running and had to be stopped.
func Install(p Place, files map[string][]byte) (running bool, err error) {
	if err := os.MkdirAll(p.Dir, 0o755); err != nil {
		return false, err
	}
	var names []string
	for _, name := range []string{update.Launcher, update.Program} {
		if len(files[name]) == 0 {
			return false, fmt.Errorf("the installer is incomplete: %s is missing", name)
		}
		if err := update.Stage(update.Staged(p.Dir, name), files[name]); err != nil {
			return false, err
		}
		names = append(names, name)
	}
	if running, err = stop(update.Staged(p.Dir, update.Program)); err != nil {
		return running, err
	}
	if err := update.Swap(p.Dir, names); err != nil {
		return running, fmt.Errorf("replacing the programs: %w", err)
	}
	launcher := filepath.Join(p.Dir, update.Launcher)
	if err := os.MkdirAll(filepath.Dir(p.Shortcut), 0o755); err != nil {
		return running, err
	}
	if err := makeShortcut(p.Shortcut, launcher, "ui", "Encrypted backup"); err != nil {
		return running, fmt.Errorf("the entry in the start menu: %w", err)
	}
	return running, register(p, files)
}

// stop ends the background service, whichever copy runs it.
func stop(program string) (was bool, err error) {
	cmd := exec.Command(program, "stop", "--json")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		why := err.Error()
		if e := (*exec.ExitError)(nil); errors.As(err, &e) && len(e.Stderr) > 0 {
			why = strings.TrimSpace(string(e.Stderr))
		}
		return false, fmt.Errorf("Stowaway is running and could not be stopped: %s", why)
	}
	var s struct{ Stopped bool }
	return json.Unmarshal(out, &s) == nil && s.Stopped, nil
}

func register(p Place, files map[string][]byte) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, p.Key, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	launcher := filepath.Join(p.Dir, update.Launcher)
	size := 0
	for _, b := range files {
		size += len(b)
	}
	var errs []error
	for name, value := range map[string]string{
		"DisplayName": "Stowaway", "DisplayVersion": repo.Version, "Publisher": "Stowaway", "InstallLocation": p.Dir,
		"DisplayIcon": launcher, "UninstallString": `"` + launcher + `" uninstall`,
		"QuietUninstallString": `"` + launcher + `" uninstall --silent`, "InstallDate": time.Now().Format("20060102"),
	} {
		errs = append(errs, k.SetStringValue(name, value))
	}
	for name, value := range map[string]uint32{"NoModify": 1, "NoRepair": 1, "EstimatedSize": uint32(size >> 10)} {
		errs = append(errs, k.SetDWordValue(name, value))
	}
	return errors.Join(errs...)
}

// Refresh corrects the version in the list of installed programs, if the copy in
// dir is the one listed there.
func Refresh(dir string) error { return refresh(uninstallKey, dir) }

func refresh(key, dir string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return nil // not installed
	}
	defer k.Close()
	where, _, err := k.GetStringValue("InstallLocation")
	if err != nil || !strings.EqualFold(filepath.Clean(where), filepath.Clean(dir)) {
		return nil
	}
	if v, _, err := k.GetStringValue("DisplayVersion"); err == nil && v == repo.Version {
		return nil
	}
	return k.SetStringValue("DisplayVersion", repo.Version)
}

// Uninstall removes what Install made. Settings, keys and backups stay.
func Uninstall(p Place) error {
	window.CloseFrom(p.Dir)
	program := filepath.Join(p.Dir, update.Program)
	if _, err := os.Stat(program); err == nil {
		if _, err := stop(program); err != nil {
			return err
		}
	}
	var errs []error
	if k, err := registry.OpenKey(registry.CURRENT_USER, p.RunKey, registry.QUERY_VALUE|registry.SET_VALUE); err == nil {
		// Only if it starts this copy.
		if v, _, err := k.GetStringValue(runValue); err == nil && strings.Contains(strings.ToLower(v), strings.ToLower(filepath.Clean(p.Dir)+`\`)) {
			errs = append(errs, k.DeleteValue(runValue))
		}
		k.Close()
	}
	gone := func(err error) error {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	errs = append(errs, gone(os.Remove(p.Shortcut)))
	update.Tidy(p.Dir)
	for _, name := range []string{update.Program, update.Launcher} {
		var err error
		for range 50 { // it takes a moment until a program that ended lets go
			if err = gone(os.Remove(filepath.Join(p.Dir, name))); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err // it stays in the list, to try again
	}
	os.Remove(p.Dir) // not if somebody put something else there
	return gone(registry.DeleteKey(registry.CURRENT_USER, p.Key))
}
