//go:build linux

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Stand-ins for browsers say which one was started, and how.
func TestAppWindow(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", ":9")
	const url = "http://127.0.0.1:1/?token=x"
	start := func() string {
		cmd := appWindow("linux", url)
		if cmd == nil {
			return ""
		}
		if !slices.Contains(cmd.Args, "--app="+url) {
			t.Errorf("started with %q", cmd.Args)
		}
		return filepath.Base(cmd.Path)
	}
	if _, err := os.Stat("/var/lib/flatpak/exports/bin"); err != nil && start() != "" {
		t.Error("found a browser where there is none")
	}
	script("xdg-settings", "echo firefox.desktop")
	script("chromium", "exit 0")
	script("google-chrome", "exit 0")
	if got := start(); got != "google-chrome" {
		t.Errorf("with another default browser: %q", got)
	}
	script("xdg-settings", "echo chromium_chromium.desktop")
	if got := start(); got != "chromium" {
		t.Errorf("not the default browser: %q", got)
	}

	// One that fails leaves the page to the ordinary way.
	script("xdg-open", `echo "$1" > "$HOME/opened"`)
	if window, err := openPage(url); !window || err != nil {
		t.Error(window, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "opened")); err == nil {
		t.Error("opened twice")
	}
	script("chromium", "exit 1")
	if window, err := openPage(url); window || err != nil {
		t.Error(window, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "opened")); string(b) != url+"\n" {
		t.Errorf("the browser got %q", b)
	}
	script("chromium", "exec /bin/sleep 3") // the first one stays
	if !staysOrSucceeds(appWindow("linux", url), 100*time.Millisecond) {
		t.Error("a browser that runs on does not count")
	}
	t.Setenv("DISPLAY", "")
	if start() != "" {
		t.Error("a window without a screen")
	}
}
