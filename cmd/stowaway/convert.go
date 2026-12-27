package main

import (
	"errors"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
)

// Snapshot paths are slash-separated and absolute: C:\Users\me is "/C/Users/me".

// snapshotPath converts a path typed by the user, native or already in snapshot
// form, to a snapshot path. cwd is the native current directory.
func snapshotPath(arg, cwd string, windows bool) (string, error) {
	if arg == "" {
		return "/", nil
	}
	if !windows {
		if !strings.HasPrefix(arg, "/") {
			arg = cwd + "/" + arg
		}
		return path.Clean(arg), nil
	}
	s := strings.ReplaceAll(arg, `\`, "/")
	s = strings.TrimPrefix(s, "//?/")
	switch {
	case strings.HasPrefix(s, "//"): // \\server\share
		return path.Clean("/UNC/" + s[2:]), nil
	case hasDrive(s):
		if len(s) > 2 && s[2] != '/' {
			return "", fmt.Errorf("%s is relative to the current folder of drive %s; write %s\\%s instead", arg, s[:2], s[:2], s[2:])
		}
		return path.Clean("/" + strings.ToUpper(s[:1]) + "/" + s[2:]), nil
	case strings.HasPrefix(arg, "/"): // already a snapshot path
		return path.Clean(s), nil
	}
	base, err := snapshotPath(cwd, "", true)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(s, "/") { // \Users: rooted on the current drive
		// The root is the drive, or the share of a network folder.
		parts, n := strings.Split(base, "/"), 2
		if len(parts) > 1 && parts[1] == "UNC" {
			n = 4
		}
		return path.Clean("/" + path.Join(append(parts[:min(n, len(parts))], s)...)), nil
	}
	return path.Join(base, s), nil
}

func hasDrive(s string) bool {
	return len(s) >= 2 && s[1] == ':' && (s[0]|0x20) >= 'a' && (s[0]|0x20) <= 'z'
}

// parseSize reads "2TB", "500 MB", "256MiB" or "1.5tb" as bytes.
func parseSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	i := 0
	for i < len(t) && (t[i] == '.' || t[i] >= '0' && t[i] <= '9') {
		i++
	}
	n, err := strconv.ParseFloat(t[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a size; write it like 500GB or 2TB", s)
	}
	units := map[string]float64{
		"b": 1, "kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12, "pb": 1e15,
		"k": 1e3, "m": 1e6, "g": 1e9, "t": 1e12,
		"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40, "pib": 1 << 50,
	}
	unit := strings.TrimSpace(t[i:])
	mult, ok := units[unit]
	if !ok {
		if unit == "" && n == 0 {
			return 0, nil
		}
		return 0, fmt.Errorf("%q needs a unit such as MB, GB or TB", s)
	}
	v := n * mult
	if math.IsInf(v, 0) || v >= math.MaxInt64 {
		return 0, errors.New("that size is too large")
	}
	return int64(math.Round(v)), nil
}

// formatSize prints decimal units, because providers bill that way.
func formatSize(b int64) string {
	if b < 0 {
		return "-" + formatSize(-b)
	}
	if b < 1000 {
		return fmt.Sprintf("%d B", b)
	}
	units := []string{"kB", "MB", "GB", "TB", "PB", "EB"}
	v := float64(b) / 1000
	i := 0
	for v >= 999.95 && i < len(units)-1 {
		v /= 1000
		i++
	}
	s := strconv.FormatFloat(v, 'f', 1, 64)
	return strings.TrimSuffix(s, ".0") + " " + units[i]
}

func formatGB(gb float64) string {
	if math.IsInf(gb, 1) {
		return "any size"
	}
	return formatSize(int64(gb * 1e9))
}

func money(v float64) string { return fmt.Sprintf("$%.2f", v) }

func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Local().Format("2006-01-02 15:04")
}
