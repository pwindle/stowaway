package pricing

import (
	"slices"
	"strings"
	"testing"
)

func TestConfigure(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	s3 := func(k string) bool {
		return slices.Contains([]string{"endpoint", "region", "bucket", "storage_class"}, k)
	}
	glacier, _ := c.Plan("aws-glacier-ir")
	out, missing, err := glacier.Configure(s3, map[string]string{"bucket": "b", "region": "eu-west-1"})
	if err != nil || len(missing) > 0 || out["storage_class"] != "GLACIER_IR" || !strings.Contains(out["endpoint"], "eu-west-1") {
		t.Errorf("%v %v %v", out, missing, err)
	}
	r2, _ := c.Plan("r2")
	if _, missing, err = r2.Configure(s3, nil); err != nil || !slices.Contains(missing, "account_id") {
		t.Errorf("%v %v", missing, err)
	}
	for _, evil := range []string{"evil.example/", "a.b", "x@evil", "a#", "-a", "a b"} {
		if out, _, err := r2.Configure(s3, map[string]string{"account_id": evil}); err == nil {
			t.Errorf("account ID %q gives endpoint %q", evil, out["endpoint"])
		}
	}
	out, missing, err = plan(t, "hippius").Configure(s3, map[string]string{"bucket": "b"})
	if err != nil || len(missing) != 0 || out["endpoint"] != "s3.hippius.com" || out["region"] != "decentralized" {
		t.Errorf("%v %v %v", out, missing, err)
	}
	if out, _, _ := r2.Configure(s3, map[string]string{"endpoint": "mine.example"}); out["endpoint"] != "mine.example" {
		t.Error("the user's own endpoint must win")
	}
	for _, p := range c.Plans {
		if p.ID == "vultr-archive" {
			continue // the tier is chosen when the storage is created, not per upload
		}
		if p.Backend == "s3" && p.Class != "hot" && p.StorageClass == "" && p.Unsupported == "" {
			t.Errorf("%s is priced as %s storage but has no storage_class, so data would be billed as standard", p.ID, p.Class)
		}
	}
}
