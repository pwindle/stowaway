package pricing

import (
	"fmt"
	"regexp"
	"strings"
)

// labelRE is what may replace a placeholder in an endpoint. The user's access
// keys go to the resulting host, so a value such as "evil.example/" must not
// be able to change which host that is.
var labelRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Configure fills in the backend settings that follow from the plan: the
// endpoint, the region, the port, and the storage class that its price is for.
// has reports whether the backend knows a setting. Settings already present in
// params win. missing names what only the user can provide.
func (p Plan) Configure(has func(key string) bool, params map[string]string) (out map[string]string, missing []string, err error) {
	out = map[string]string{}
	for k, v := range params {
		if v = strings.TrimSpace(v); v != "" {
			out[k] = v
		}
	}
	if out["region"] == "" && p.DefaultRegion != "" {
		out["region"] = p.DefaultRegion
	}
	if out["username"] == "" && out["user"] != "" {
		out["username"] = out["user"]
	}
	address := ""
	for _, k := range []string{"endpoint", "host", "url"} {
		if has(k) {
			address = k
			break
		}
	}
	if address != "" && out[address] == "" && p.EndpointTemplate != "" {
		full := placeholderRE.ReplaceAllStringFunc(p.EndpointTemplate, func(m string) string {
			name := m[1 : len(m)-1]
			v := strings.ToLower(out[name])
			if name == "account_endpoint" && v == "" {
				name = address // the provider shows a complete address: ask for that
			}
			if v == "" {
				missing = append(missing, name)
			} else if !labelRE.MatchString(v) {
				err = fmt.Errorf("%q is not a valid %s for %s", out[name], strings.ReplaceAll(name, "_", " "), p.Provider)
			}
			return v
		})
		if err != nil {
			return nil, nil, err
		}
		if len(missing) == 0 {
			if address == "url" && !strings.Contains(full, "://") {
				full = "https://" + full
			}
			out[address] = full
		}
	}
	if has("user") && out["user"] == "" && out["username"] != "" {
		out["user"] = out["username"]
	}
	if has("port") && out["port"] == "" && p.Port != 0 {
		out["port"] = fmt.Sprint(p.Port)
	}
	if has("storage_class") && out["storage_class"] == "" && p.StorageClass != "" {
		out["storage_class"] = p.StorageClass
	}
	for _, k := range []string{"account_id", "account_endpoint", "username", "region"} {
		if !has(k) {
			delete(out, k)
		}
	}
	return out, missing, nil
}

var placeholderRE = regexp.MustCompile(`\{[a-z_]+\}`)
