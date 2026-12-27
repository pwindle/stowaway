package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"stowaway/internal/repo"
)

const (
	settingsFormat  = "stowaway-settings"
	settingsVersion = 1
)

// SettingsFile is what the user can save and take to another computer. It holds
// no secret of the storage and nothing that opens the backup.
type SettingsFile struct {
	Format        string    `json:"format"`
	FormatVersion int       `json:"format_version"`
	Made          time.Time `json:"made"`
	By            string    `json:"by"` // version of Stowaway
	Settings      Config    `json:"settings"`
}

// ReadSettings is a file read by ParseSettings, with what the user should know.
type ReadSettings struct {
	Settings Config `json:"settings"`
	// Missing lists folders to back up that this computer does not have.
	Missing []string `json:"missing"`
}

// ExportSettings returns the settings of this computer. The storage is described,
// but the names under which its secrets are kept here are left out, too.
func (a *App) ExportSettings() (*SettingsFile, error) {
	c, err := a.config()
	if err != nil {
		return nil, err
	}
	return a.exportOf(c)
}

func (a *App) exportOf(c Config) (*SettingsFile, error) {
	c = c.clone()
	c.RepoID, c.SecretRef = "", ""
	for _, d := range c.places() {
		for k, v := range d.Params { // an address can hold a password
			if u, err := url.Parse(v); err == nil && u.User != nil {
				u.User = url.User(u.User.Username())
				d.Params[k] = u.String()
			}
		}
	}
	return &SettingsFile{Format: settingsFormat, FormatVersion: settingsVersion, Made: a.now().UTC().Truncate(time.Second), By: repo.Version, Settings: c}, nil
}

// ParseSettings reads what ExportSettings made. It changes nothing: pass the
// result to UpdateConfig, which leaves the storage as it is, or to Setup.
func ParseSettings(b []byte) (*ReadSettings, error) {
	var f struct {
		Format        string          `json:"format"`
		FormatVersion int             `json:"format_version"`
		Settings      json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(b, &f) != nil || f.Format != settingsFormat || f.FormatVersion < 1 || len(f.Settings) == 0 {
		return nil, errors.New("this is not a settings file of Stowaway")
	}
	if f.FormatVersion > settingsVersion {
		return nil, errors.New("this settings file is from a newer Stowaway; please update first")
	}
	c := defaultConfig()
	c.Retention = repo.Policy{} // rules that are not in the file are not wanted
	if err := json.Unmarshal(f.Settings, &c); err != nil {
		return nil, fmt.Errorf("the settings file is damaged: %w", err)
	}
	c.Version, c.RepoID, c.SecretRef = configVersion, "", ""
	c.Schedule = withScheduleDefaults(c.Schedule)
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("the settings file cannot be used: %w", err)
	}
	r := &ReadSettings{Settings: c, Missing: []string{}}
	for _, s := range c.Sources {
		if _, err := os.Stat(s); err != nil {
			r.Missing = append(r.Missing, s)
		}
	}
	return r, nil
}
