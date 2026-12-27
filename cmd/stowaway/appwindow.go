package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Browsers made from Chromium can show a page in a window without tabs and an
// address bar. macOS and Linux get such a window; Windows has internal/window.
// The browser uses its ordinary profile, so nothing is left behind.
var appBrowsers = []struct {
	word string   // part of the name that Linux has for the default browser
	mac  string   // in a folder of applications
	bins []string // on Linux; those with dots are from Flatpak
}{
	{"chrome", "Google Chrome.app", []string{"google-chrome-stable", "google-chrome", "com.google.Chrome"}},
	{"edge", "Microsoft Edge.app", []string{"microsoft-edge-stable", "microsoft-edge", "com.microsoft.Edge"}},
	{"brave", "Brave Browser.app", []string{"brave-browser", "brave-browser-stable", "brave", "com.brave.Browser"}},
	{"chromium", "Chromium.app", []string{"chromium", "chromium-browser", "org.chromium.Chromium"}},
	{"vivaldi", "Vivaldi.app", []string{"vivaldi-stable", "vivaldi", "com.vivaldi.Vivaldi"}},
}

var extraBrowserArgs []string // for tests

// openPage shows an address in a window without the parts of a browser, or else
// in the browser. window says which.
func openPage(url string) (window bool, err error) {
	if cmd := appWindow(runtime.GOOS, url); cmd != nil && staysOrSucceeds(cmd, 2*time.Second) {
		return true, nil
	}
	return false, openBrowser(url)
}

// appWindow returns the command that opens the window, or nil if there is no
// browser for it. On Linux the default browser comes first, if it can do it.
func appWindow(goos, url string) *exec.Cmd {
	home, _ := os.UserHomeDir()
	// A browser that was never used first asks questions, and shows nothing until
	// they are answered. It asks them when it is opened on its own instead.
	args := []string{"--app=" + url, "--window-size=1200,860", "--no-first-run", "--no-default-browser-check"}
	args = append(args, extraBrowserArgs...)
	switch goos {
	case "darwin":
		for _, b := range appBrowsers {
			for _, dir := range []string{"/Applications", filepath.Join(home, "Applications")} {
				app := filepath.Join(dir, b.mac)
				if _, err := os.Stat(app); err == nil {
					// Without -n a browser that runs already does not get the arguments.
					return exec.Command("open", append([]string{"-n", "-a", app, "--args"}, args...)...)
				}
			}
		}
	case "linux":
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return nil
		}
		usual, _ := exec.Command("xdg-settings", "get", "default-web-browser").Output()
		var found string
		for _, b := range appBrowsers {
			path := findBrowser(home, b.bins)
			if path == "" {
				continue
			}
			if strings.Contains(strings.ToLower(string(usual)), b.word) {
				found = path
				break
			}
			if found == "" {
				found = path
			}
		}
		if found != "" {
			return exec.Command(found, args...)
		}
	}
	return nil
}

func findBrowser(home string, bins []string) string {
	for _, name := range bins {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
		// Flatpak's folders are often not in PATH.
		for _, dir := range []string{"/var/lib/flatpak/exports/bin", filepath.Join(home, ".local/share/flatpak/exports/bin")} {
			if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return path
			}
		}
	}
	return ""
}

// staysOrSucceeds starts a browser. It ends at once if it hands the page to one
// that runs already, stays if it is the first, and fails for example as root.
func staysOrSucceeds(cmd *exec.Cmd, patience time.Duration) bool {
	detach(cmd) // or else closing the terminal closes the browser
	if cmd.Start() != nil {
		return false
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		return err == nil
	case <-time.After(patience):
		return true
	}
}
