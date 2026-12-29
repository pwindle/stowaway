package app

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"rsc.io/qr"

	"stowaway/internal/crypto"
	"stowaway/internal/pricing"
	"stowaway/internal/storage"
)

// A recovery kit says where a backup is, so that the passphrase or the recovery
// key is all that is needed besides it. It never holds either of them.
//
// Its code is kitPrefix, the zlib-compressed JSON of a kitData in base64url, and
// a dot, so that it can be found in a longer text.
const (
	kitPrefix  = "STOWAWAY-KIT-1:"
	maxKitJSON = 64 << 10
)

// Kit is what a recovery kit shows.
type Kit struct {
	Code       string     `json:"code"`
	QR         *QRCode    `json:"qr,omitempty"` // nil if the code is too long for one
	RepoID     string     `json:"repo_id"`
	Host       string     `json:"host"`
	Made       time.Time  `json:"made"`
	Redundancy Redundancy `json:"redundancy"`
	Places     []KitPlace `json:"places"`
	Copies     []KitPlace `json:"copies"` // each is a complete backup of its own
	Text       string     `json:"text"`   // all of it, to save as a file
}

// KitPlace describes one storage location for people.
type KitPlace struct {
	Name  string    `json:"name"`
	Type  string    `json:"type"`
	Title string    `json:"title"` // the provider, or the kind of storage
	URL   string    `json:"url,omitempty"`
	Rows  []KitText `json:"rows"`
	Needs []string  `json:"needs"` // what has to be entered, as it is not in the kit
	// HasKey means that sign-in details are in the kit. CanWrite means that they
	// can also change the backup, which a kit does not need.
	HasKey   bool `json:"has_key"`
	CanWrite bool `json:"can_write"`
}

// KitText is one line of a KitPlace.
type KitText struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// QRCode is a square of Size modules. Path draws the dark ones, as SVG path data.
type QRCode struct {
	Size int    `json:"size"`
	Path string `json:"path"`
}

// KitContents is what ParseKit reads from a code.
type KitContents struct {
	RepoID       string             `json:"repo_id"`
	Host         string             `json:"host"`
	Made         time.Time          `json:"made"`
	Redundancy   Redundancy         `json:"redundancy"`
	Destinations []DestinationInput `json:"destinations"`
	Copies       []DestinationInput `json:"copies"`
}

// The names are short because every character makes the QR code larger.
type kitData struct {
	Repo   string     `json:"i"`
	Host   string     `json:"h,omitempty"`
	Made   int64      `json:"t"`
	Data   int        `json:"d"`
	Parity int        `json:"p,omitempty"`
	Places []kitPlace `json:"a"`
	Copies []kitPlace `json:"c,omitempty"`
}

type kitPlace struct {
	Name    string            `json:"n"`
	Type    string            `json:"y"`
	Plan    string            `json:"l,omitempty"`
	Params  map[string]string `json:"o,omitempty"`
	Secrets map[string]string `json:"s,omitempty"`
}

// portable drops settings that mean something on one computer only, or that name
// a program: a code from somebody else must not be able to run anything.
func portable(typ string, params map[string]string) map[string]string {
	out := map[string]string{}
	t, _ := storage.Lookup(typ)
	for _, f := range t.Fields {
		v := params[f.Key]
		if v == "" || f.Secret || v == f.Default || typ == "plugin" ||
			slices.Contains([]string{"known_hosts", "config_file", "rclone_path", "create_bucket", "delete_versions"}, f.Key) {
			continue
		}
		// rclone takes options, even commands, in names such as ":sftp,ssh=...:".
		if typ == "rclone" && f.Key == "remote" && (strings.HasPrefix(v, "-") || strings.HasPrefix(v, ":") || strings.Contains(v, ",")) {
			continue
		}
		out[f.Key] = v
	}
	return out
}

// RecoveryKit makes the kit of the configured backup. secrets are sign-in details
// to include, by the name of the destination or copy; they should be able to read
// only. They are tried out first. Those that this computer uses are never included.
func (a *App) RecoveryKit(ctx context.Context, secrets map[string]map[string]string) (*Kit, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	f, err := a.exportOf(cfg) // without passwords in addresses
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	k := &Kit{RepoID: cfg.RepoID, Host: host, Made: f.Made, Redundancy: cfg.Redundancy, Places: []KitPlace{}, Copies: []KitPlace{}}
	data := kitData{Repo: cfg.RepoID, Host: host, Made: f.Made.Unix(), Data: cfg.Redundancy.Data, Parity: cfg.Redundancy.Parity}
	cat, _ := a.catalog()
	add := func(d Destination, places *[]KitPlace, codes *[]kitPlace) error {
		own := maps.Clone(secrets[d.Name])
		maps.DeleteFunc(own, func(_, v string) bool { return strings.TrimSpace(v) == "" })
		p := describePlace(cat, d, own)
		if len(own) > 0 {
			in := DestinationInput{Destination: d, Secrets: own}
			if err := a.sameBackup(ctx, cfg, in); err != nil {
				return fmt.Errorf("destination %q: %w", d.Name, redact(err, own))
			}
			p.HasKey, p.CanWrite = true, canWrite(ctx, in)
		}
		*places = append(*places, p)
		*codes = append(*codes, kitPlace{Name: d.Name, Type: d.Type, Plan: d.PlanID, Params: portable(d.Type, d.Params), Secrets: own})
		return nil
	}
	for _, d := range f.Settings.Destinations {
		if err := add(d, &k.Places, &data.Places); err != nil {
			return nil, err
		}
	}
	for _, d := range f.Settings.Copies {
		if len(secrets[d.Name]) > 0 {
			return nil, fmt.Errorf("destination %q: sign-in details can only be added for the main backup", d.Name)
		}
		if err := add(d, &k.Copies, &data.Copies); err != nil {
			return nil, err
		}
	}
	if k.Code, err = encodeKit(data); err != nil {
		return nil, err
	}
	k.QR = qrCode(k.Code)
	k.Text = k.text()
	return k, nil
}

func (k *Kit) text() string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\r\n", args...) }
	line("STOWAWAY RECOVERY KIT")
	line("")
	line("This says where the backup of %s is. You also need your passphrase or your", k.Host)
	line("recovery key, which are not in here. Keep this away from that computer, for")
	line("example in a password manager.")
	line("")
	line("TO GET YOUR FILES BACK, on any computer:")
	line("1. Install Stowaway from https://github.com/pwindle/stowaway/releases")
	line("2. Choose \"Get my files back\" and open this file, or paste its code.")
	line("3. Enter your passphrase or your recovery key.")
	line("")
	line("WHERE THE BACKUP IS")
	if r := k.Redundancy; r.Data+r.Parity > 1 {
		line("It is spread over %d places. Any %d of them are enough.", r.Data+r.Parity, r.Data)
	}
	place := func(p KitPlace) {
		line("")
		line("%s (%s)", p.Title, p.Name)
		for _, r := range p.Rows {
			line("  %s: %s", r.Label, r.Value)
		}
		if p.HasKey {
			line("  The sign-in details are in the code below.")
		}
		if len(p.Needs) > 0 {
			line("  Not in this kit, get it from the provider: %s", strings.Join(p.Needs, ", "))
		}
	}
	for _, p := range k.Places {
		place(p)
	}
	if len(k.Copies) > 0 {
		line("")
		line("SECOND COPIES (each is complete)")
	}
	for _, p := range k.Copies {
		place(p)
	}
	line("")
	line("CODE")
	line("%s", k.Code)
	line("")
	line("Backup %s. Made %s.", k.RepoID, k.Made.Format("2 January 2006"))
	return b.String()
}

// canWrite tries to write to a destination. The kit warns if that works.
func canWrite(ctx context.Context, d DestinationInput) bool {
	b, err := openBackend(ctx, d, true)
	if err != nil {
		return false
	}
	defer b.Close()
	key := "locks/probe-" + crypto.RandomHex(12)
	if b.Put(ctx, key, []byte("probe")) != nil {
		return false
	}
	b.Delete(context.WithoutCancel(ctx), key)
	return true
}

func describePlace(cat *pricing.Catalog, d Destination, own map[string]string) KitPlace {
	t, ok := storage.Lookup(d.Type)
	p := KitPlace{Name: d.Name, Type: d.Type, Title: d.Type, Rows: []KitText{}, Needs: []string{}}
	if ok {
		p.Title = t.Title
	}
	if cat != nil {
		if plan, ok := cat.Plan(d.PlanID); ok {
			p.Title, p.URL = plan.Provider+" "+plan.Name, plan.KeysURL
		}
	}
	for _, f := range t.Fields {
		switch {
		case f.Secret:
			// A login needs one of several secrets, so the optional ones used here count.
			if own[f.Key] == "" && slices.Contains(d.SecretKeys, f.Key) {
				p.Needs = append(p.Needs, f.Label)
			}
		case d.Params[f.Key] != "" && d.Params[f.Key] != f.Default:
			p.Rows = append(p.Rows, KitText{f.Label, d.Params[f.Key]})
		}
	}
	return p
}

func encodeKit(d kitData) (string, error) {
	js, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	z, err := zlib.NewWriterLevel(&b, zlib.BestCompression)
	if err != nil {
		return "", err
	}
	z.Write(js)
	if err := z.Close(); err != nil {
		return "", err
	}
	return kitPrefix + base64.RawURLEncoding.EncodeToString(b.Bytes()) + ".", nil
}

// qrCode returns nil if the text does not fit.
func qrCode(text string) *QRCode {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		if c, err = qr.Encode(text, qr.L); err != nil {
			return nil
		}
	}
	var path strings.Builder
	for y := range c.Size {
		for x := 0; x < c.Size; x++ {
			from := x
			for x < c.Size && c.Black(x, y) {
				x++
			}
			if x > from {
				fmt.Fprintf(&path, "M%d %dh%dv1H%dz", from, y, x-from, from)
			}
		}
	}
	return &QRCode{Size: c.Size, Path: path.String()}
}

var errNoKit = errors.New("there is no recovery kit code in this text. It starts with " + kitPrefix + " and ends with a dot")

// ParseKit finds the code of a recovery kit in a text, such as the whole file
// that was saved, and reads it. Nothing is contacted.
func ParseKit(text string) (*KitContents, error) {
	_, code, ok := strings.Cut(text, kitPrefix)
	if !ok {
		return nil, errNoKit
	}
	code, _, ok = strings.Cut(code, ".")
	if !ok {
		return nil, errors.New("the end of the recovery kit code is missing; copy all of it, with the dot at its end")
	}
	damaged := errors.New("the recovery kit code is damaged; copy all of it again")
	raw, err := base64.RawURLEncoding.DecodeString(strings.Join(strings.Fields(code), "")) // e-mail and PDF break lines
	if err != nil {
		return nil, damaged
	}
	z, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, damaged
	}
	js, err := io.ReadAll(io.LimitReader(z, maxKitJSON+1))
	var d kitData
	if err != nil || len(js) > maxKitJSON || json.Unmarshal(js, &d) != nil {
		return nil, damaged
	}
	read := func(list []kitPlace) ([]DestinationInput, error) {
		out := []DestinationInput{}
		for _, p := range list {
			t, ok := storage.Lookup(p.Type)
			if !ok {
				return nil, fmt.Errorf("this kit uses storage of the kind %q, which this version does not know; update Stowaway first", p.Type)
			}
			in := DestinationInput{Destination: Destination{Name: p.Name, PlanID: p.Plan, Type: p.Type, Params: portable(p.Type, p.Params)}, Secrets: map[string]string{}}
			for _, f := range t.Fields {
				if v := p.Secrets[f.Key]; v != "" && f.Secret && p.Type != "plugin" {
					in.Secrets[f.Key] = v
					in.SecretKeys = append(in.SecretKeys, f.Key)
				}
			}
			out = append(out, in)
		}
		return out, nil
	}
	k := &KitContents{RepoID: d.Repo, Host: d.Host, Made: time.Unix(d.Made, 0).UTC(), Redundancy: Redundancy{Data: d.Data, Parity: d.Parity}}
	if k.Destinations, err = read(d.Places); err != nil {
		return nil, err
	}
	if k.Copies, err = read(d.Copies); err != nil {
		return nil, err
	}
	var places []Destination
	for _, p := range k.Destinations {
		places = append(places, p.Destination)
	}
	if validateLayout(places, k.Redundancy) != nil {
		return nil, damaged
	}
	return k, nil
}
