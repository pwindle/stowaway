//go:build !windows

package duplicati

import "os"

// folderFor returns the folder that Duplicati has a name for, or "".
func folderFor(name string) string {
	if name == "HOME" {
		home, _ := os.UserHomeDir()
		return home
	}
	return ""
}
