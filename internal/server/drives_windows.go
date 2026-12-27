package server

import "syscall"

var getLogicalDrives = syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalDrives")

// driveRoots lists the drives that exist, without touching them: asking a
// disconnected network drive can block for a long time.
func driveRoots() ([]string, bool) {
	mask, _, _ := getLogicalDrives.Call()
	var out []string
	for i := range 26 {
		if mask&(1<<i) != 0 {
			out = append(out, string(rune('A'+i))+`:\`)
		}
	}
	return out, true
}
