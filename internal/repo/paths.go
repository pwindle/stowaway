package repo

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

func splitPath(p string) []string {
	p = strings.Trim(path.Clean("/"+p), "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// SnapshotPath converts an absolute path of this computer to the form used in
// snapshots: C:\Users\me is "/C/Users/me", \\nas\files\x is "/UNC/nas/files/x",
// and /home/me stays as it is.
func SnapshotPath(native string) (string, error) { return snapshotPath(runtime.GOOS, native) }

func snapshotPath(goos, native string) (string, error) {
	if goos != "windows" {
		if !strings.HasPrefix(native, "/") {
			return "", fmt.Errorf("%q is not an absolute path", native)
		}
		return path.Clean(native), nil
	}
	p := strings.ReplaceAll(native, `\`, "/")
	p = strings.TrimPrefix(p, "//?/")
	if rest, ok := strings.CutPrefix(p, "UNC/"); ok && strings.HasPrefix(native, `\\?\`) {
		p = "//" + rest
	}
	if rest, ok := strings.CutPrefix(p, "//"); ok {
		segs := splitPath(rest)
		if len(segs) < 2 {
			return "", fmt.Errorf("%q does not name a network share", native)
		}
		return "/UNC/" + strings.Join(segs, "/"), nil
	}
	if len(p) < 2 || p[1] != ':' || !isLetter(p[0]) || (len(p) > 2 && p[2] != '/') {
		return "", fmt.Errorf("%q is not an absolute path", native)
	}
	return path.Clean("/" + strings.ToUpper(p[:1]) + "/" + p[2:]), nil
}

func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

// NativePath reverses SnapshotPath for a snapshot made on this kind of system.
func NativePath(snap string) (string, error) { return nativePath(runtime.GOOS, snap) }

func nativePath(goos, snap string) (string, error) {
	if goos != "windows" {
		return path.Clean("/" + snap), nil
	}
	segs := splitPath(snap)
	for i, s := range segs {
		if err := windowsName(s); err != nil && !(i == 0 && len(s) == 1) {
			return "", err
		}
	}
	switch {
	case len(segs) == 0:
		return "", errors.New("the root of a snapshot has no path on Windows")
	case segs[0] == "UNC" && len(segs) >= 3:
		return `\\` + strings.Join(segs[1:], `\`), nil
	case len(segs[0]) == 1 && isLetter(segs[0][0]):
		return strings.ToUpper(segs[0]) + `:\` + strings.Join(segs[1:], `\`), nil
	}
	return "", fmt.Errorf("%s has no equivalent on Windows; restore it into a folder instead", snap)
}

// windowsName reports why a name cannot be created on Windows. Without this
// check "a:b" would write a hidden stream of the file "a", and "NUL" a device.
func windowsName(s string) error {
	bad := func(why string) error { return fmt.Errorf("the name %q cannot exist on Windows (%s)", s, why) }
	for _, c := range s {
		if c < 32 || strings.ContainsRune(`<>:"/\|?*`, c) {
			return bad(fmt.Sprintf("it contains %q", c))
		}
	}
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, " ") {
		return bad("it ends with a dot or space")
	}
	base, _, _ := strings.Cut(strings.ToUpper(s), ".")
	base = strings.TrimRight(base, " ")
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return bad("it is a device name")
	}
	if r := []rune(base); len(r) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) &&
		strings.ContainsRune("0123456789\u00b9\u00b2\u00b3", r[3]) {
		return bad("it is a device name")
	}
	return nil
}

// restorePath joins a snapshot path below target.
func restorePath(target, snap string) (string, error) {
	segs := splitPath(snap)
	if runtime.GOOS == "windows" {
		for _, s := range segs {
			if err := windowsName(s); err != nil {
				return "", err
			}
		}
	}
	return filepath.Join(append([]string{target}, segs...)...), nil
}
