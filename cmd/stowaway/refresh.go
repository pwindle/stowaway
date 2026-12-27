package main

import "stowaway/internal/install"

// refreshInstall keeps what Windows shows in its list of programs right after
// an update.
func refreshInstall(u *updater, logf func(string, ...any)) {
	if err := install.Refresh(u.dir()); err != nil {
		logf("the list of installed programs could not be updated: %v", err)
	}
}
