package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"stowaway/internal/repo"
)

func TestSettingsFile(t *testing.T) {
	here := t.TempDir()
	c := defaultConfig()
	c.RepoID, c.SecretRef = "the-repo", "the-ref"
	c.Destinations = []Destination{{Name: "b2", Type: "s3", Params: map[string]string{"bucket": "x", "url": "https://me:hush@example.com/"}, SecretKeys: []string{"secret_key"}}}
	c.Redundancy = Redundancy{Data: 1}
	c.Sources, c.Excludes = []string{here, here + "-gone"}, []string{"*.iso"}
	c.Retention, c.Simple, c.TrashDays = repo.Policy{Daily: 9}, true, 12
	a := &App{cfg: c, configured: true, clock: systemClock{}}
	f, err := a.exportOf(c)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f)
	for _, bad := range []string{"the-repo", "the-ref", "hush"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("the file holds %s", bad)
		}
	}
	r, err := ParseSettings(b)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{here + "-gone"}; !reflect.DeepEqual(r.Missing, want) {
		t.Errorf("missing %q", r.Missing)
	}
	c.RepoID, c.SecretRef = "", ""
	c.Destinations[0].Params["url"] = "https://me@example.com/"
	if !reflect.DeepEqual(r.Settings, c) {
		t.Errorf("%+v\nis not\n%+v", r.Settings, c)
	}
	for name, text := range map[string]string{
		"nothing": "", "other JSON": `{"a":1}`, "a list": `[]`,
		"newer":        strings.Replace(string(b), `"format_version":1`, `"format_version":2`, 1),
		"bad schedule": strings.Replace(string(b), `"mode":"interval"`, `"mode":"never"`, 1),
		"cut off":      string(b[:len(b)/2]),
	} {
		if _, err := ParseSettings([]byte(text)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
