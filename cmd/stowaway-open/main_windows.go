// Command stowaway-open shows Stowaway in a window, and runs stowaway.exe without
// a console: from the start menu, at sign-in, and to uninstall it.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/crypto"
	"stowaway/internal/install"
	"stowaway/internal/tray"
	"stowaway/internal/update"
	"stowaway/internal/window"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{window.Command}
	}
	exe, err := os.Executable()
	if err == nil {
		switch args[0] {
		case window.Command, "ui":
			err = open(filepath.Dir(exe))
		case "uninstall":
			err = uninstall(exe, slices.Contains(args, "--silent"))
		case "uninstall-from": // a copy of this program, see uninstall
			err = uninstallFrom(args[1:])
		default:
			err = run(filepath.Dir(exe), args)
		}
	}
	if err != nil {
		if !slices.Contains(args, "--silent") {
			tray.Tell("Stowaway", err.Error())
		}
		os.Exit(1)
	}
}

// open shows the page in the window of Stowaway, or in the browser if this
// computer cannot show the window.
func open(dir string) error {
	page := func() (p struct{ URL, Home string }, err error) {
		out, err := output(dir, "ui", "--for-window")
		if err != nil {
			return p, err
		}
		return p, json.Unmarshal(out, &p)
	}
	browser := func() error { return run(dir, []string{"ui", "--browser"}) }
	p, err := page()
	if err != nil {
		return err
	}
	err = window.Show(window.Options{
		Home: p.Home, URL: p.URL, Open: openBrowser, Browser: browser,
		Link: func() (string, error) { p, err := page(); return p.URL, err },
	})
	if err != nil {
		return browser()
	}
	return nil
}

func openBrowser(url string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Run()
}

func run(dir string, args []string) error {
	_, err := output(dir, args...)
	return err
}

func output(dir string, args ...string) ([]byte, error) {
	update.Recover(dir, update.Program)
	cmd := exec.Command(filepath.Join(dir, update.Program), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	var out, msg bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &msg
	err := cmd.Run()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("Stowaway is not complete. Run its installer again; your settings and backups are not affected.")
	}
	if text := strings.TrimSpace(msg.String()); err != nil && text != "" {
		return nil, errors.New(text)
	}
	return out.Bytes(), err
}

// uninstall goes on in a copy of this program, because Windows does not delete a
// program while it runs.
func uninstall(exe string, silent bool) error {
	if !silent && !tray.Ask("Uninstall Stowaway?", "Backups of this computer stop.\n\nWhat is backed up stays where it is, and so do your settings and keys on this computer, in case you come back.", "Uninstall", "Cancel") {
		return nil
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(os.TempDir(), "stowaway-uninstall-*.exe"))
	for _, p := range old {
		os.Remove(p)
	}
	tmp := filepath.Join(os.TempDir(), "stowaway-uninstall-"+crypto.RandomHex(8)+".exe")
	if err := update.Stage(tmp, b); err != nil {
		return err
	}
	args := []string{"uninstall-from", filepath.Dir(exe)}
	if silent {
		args = append(args, "--silent")
	}
	cmd := exec.Command(tmp, args...)
	cmd.Dir = os.TempDir() // or else the folder is in use
	return cmd.Start()
}

func uninstallFrom(args []string) error {
	if len(args) == 0 {
		return errors.New("no folder was named")
	}
	p, err := install.Usual(args[0])
	if err != nil {
		return err
	}
	if err := install.Uninstall(p); err != nil {
		return err
	}
	if home, err := app.DefaultHome(); err == nil {
		for range 30 { // what draws the window ends a moment later
			if os.RemoveAll(filepath.Join(home, window.Folder)) == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !slices.Contains(args, "--silent") {
		tray.Tell("Stowaway", "Stowaway has been uninstalled. Your backups are where they were.")
	}
	return nil
}
