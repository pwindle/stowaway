package duplicati

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// folderFor returns the folder that Duplicati has a name for, or "".
func folderFor(name string) string {
	ids := map[string]*windows.KNOWNFOLDERID{
		"MY_DOCUMENTS": windows.FOLDERID_Documents,
		"MY_MUSIC":     windows.FOLDERID_Music,
		"MY_PICTURES":  windows.FOLDERID_Pictures,
		"MY_VIDEOS":    windows.FOLDERID_Videos,
		"MY_DOWNLOADS": windows.FOLDERID_Downloads,
		"DESKTOP":      windows.FOLDERID_Desktop,
	}
	home, _ := os.UserHomeDir()
	if name == "HOME" {
		return home
	}
	if user, ok := strings.CutPrefix(name, "USER_HOME_"); ok && strings.EqualFold(user, home[strings.LastIndexByte(home, '\\')+1:]) {
		return home
	}
	if id := ids[name]; id != nil {
		if p, err := windows.KnownFolderPath(id, 0); err == nil {
			return p
		}
	}
	return ""
}
