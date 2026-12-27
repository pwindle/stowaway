package app

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"stowaway/internal/update"
)

// autostarter registers the background service to start at login. Tests
// replace it so that they never touch the real system settings.
type autostarter interface {
	Enabled() (bool, error)
	// Set enables starting exe with "serve" for the settings in home, or
	// disables it.
	Set(enabled bool, exe, home string) error
}

// Autostart controls whether the background service starts at login.
func (a *App) Autostart() (bool, error) { return a.auto.Enabled() }

// SetAutostart enables or disables starting the service at login.
func (a *App) SetAutostart(enabled bool) error {
	var exe string
	if enabled {
		var err error
		if exe, err = os.Executable(); err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		// The installed copy has a launcher that opens no console window.
		if open := filepath.Join(filepath.Dir(exe), update.Launcher); runtime.GOOS == "windows" {
			if _, err := os.Stat(open); err == nil {
				exe = open
			}
		}
	}
	return a.auto.Set(enabled, exe, a.home)
}

// serveArgs are the arguments of the command registered to run at login. A
// login does not see STOWAWAY_HOME, so any other home has to be named.
func serveArgs(home string) []string {
	args := []string{"serve"}
	if usual, err := standardHome(); home != "" && (err != nil || !samePath(home, usual)) {
		args = append(args, "--home", home)
	}
	return args
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// The three formats are built here, so that each is tested on every system.

// windowsCommand is the value under the registry's Run key.
func windowsCommand(exe, home string) string {
	// Windows paths cannot contain quotes, but backslashes right before the
	// closing one would escape it.
	quote := func(s string) string {
		return `"` + s + s[len(strings.TrimRight(s, `\`)):] + `"`
	}
	cmd := quote(exe)
	// In the background, because the console window of a program started here
	// would stay open.
	for _, a := range append(serveArgs(home), "--background") {
		if a == home {
			a = quote(a)
		}
		cmd += " " + a
	}
	return cmd
}

// launchdPlist is the launch agent of macOS. Like systemd, launchd watches the
// program it starts and ends what that leaves behind, so the service must not
// put itself in the background.
func launchdPlist(exe, home string) ([]byte, error) {
	var args bytes.Buffer
	for _, a := range append([]string{exe}, serveArgs(home)...) {
		args.WriteString("<string>")
		if err := xml.EscapeText(&args, []byte(a)); err != nil {
			return nil, err
		}
		args.WriteString("</string>")
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
	<key>Label</key><string>io.stowaway.agent</string>
	<key>ProgramArguments</key><array>` + args.String() + `</array>
	<key>RunAtLoad</key><true/>
</dict></plist>
`), nil
}

// systemdUnit is the user unit of Linux.
func systemdUnit(exe, home string) []byte {
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, `%`, `%%`, `$`, `$$`)
	quote := func(s string) string { return `"` + escape.Replace(s) + `"` }
	cmd := quote(exe)
	for _, a := range serveArgs(home) {
		if a == home {
			a = quote(a)
		}
		cmd += " " + a
	}
	return []byte("[Unit]\nDescription=Stowaway backup\n\n[Service]\nExecStart=" + cmd +
		"\nRestart=on-failure\nRestartSec=60\n\n[Install]\nWantedBy=default.target\n")
}
