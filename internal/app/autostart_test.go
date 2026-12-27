package app

import (
	"path/filepath"
	"strings"
	"testing"
)

// Only the text is tested: the real registry and login items are never touched.
func TestAutostartCommands(t *testing.T) {
	usual, err := standardHome()
	if err != nil {
		t.Skip(err)
	}
	const custom = `/srv/my "backups" & 100% $x`

	if got, want := windowsCommand(`C:\Program Files\s.exe`, usual), `"C:\Program Files\s.exe" serve --background`; got != want {
		t.Error(got)
	}
	if got, want := windowsCommand(`C:\s.exe`, `D:\my data`), `"C:\s.exe" serve --home "D:\my data" --background`; got != want {
		t.Error(got)
	}
	// A trailing backslash must not swallow the closing quote.
	if got := windowsCommand(`C:\s.exe`, `E:\`); filepath.Separator == '\\' && !strings.HasSuffix(got, `--home "E:\\" --background`) {
		t.Error(got)
	}

	plist, err := launchdPlist("/opt/s", custom)
	if err != nil || !strings.Contains(string(plist), "<string>/opt/s</string><string>serve</string>"+
		"<string>--home</string><string>/srv/my &#34;backups&#34; &amp; 100% $x</string></array>") {
		t.Errorf("%v\n%s", err, plist)
	}
	if plist, _ = launchdPlist("/opt/s", usual); strings.Contains(string(plist), "--home") {
		t.Errorf("%s", plist)
	}

	unit := string(systemdUnit("/opt/my s", custom))
	if !strings.Contains(unit, "\nExecStart=\"/opt/my s\" serve --home \"/srv/my \\\"backups\\\" & 100%% $$x\"\n") {
		t.Error(unit)
	}
	if unit = string(systemdUnit("/opt/s", usual)); !strings.Contains(unit, "ExecStart=\"/opt/s\" serve\n") {
		t.Error(unit)
	}
}
