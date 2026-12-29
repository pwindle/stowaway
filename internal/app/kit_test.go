package app

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rsc.io/qr"

	"stowaway/internal/storage"
	_ "stowaway/internal/storage/all"
)

// contents is every file below dir, to see that nothing there changes.
func contents(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			var b []byte
			if !d.IsDir() {
				b, err = os.ReadFile(p)
			}
			out[p] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestGetFilesBackWithKit(t *testing.T) {
	for _, r := range []Redundancy{{Data: 1}, {Data: 2, Parity: 1}} {
		ctx := context.Background()
		src, files := sources(t)
		a := newApp(t, t.TempDir())
		a.secrets.ring = &fakeRing{}
		var dests []DestinationInput
		var dirs []string
		for i := range r.Data + r.Parity {
			dir := filepath.Join(t.TempDir(), "disk")
			dirs = append(dirs, dir)
			dests = append(dests, local("disk"+string(rune('A'+i)), dir))
		}
		made := setup(t, a, src, r, dests...)
		finished(t, a, JobDone)(a.StartBackup("user", false))
		finished(t, a, JobDone)(a.StartBackup("user", true))
		kit, err := a.RecoveryKit(ctx, nil)
		if err != nil || kit.QR == nil {
			t.Fatal(kit, err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(kit.Text, "horse") || strings.Contains(kit.Text, made.RecoveryKey) {
			t.Fatal("the kit opens the backup by itself")
		}
		if r.Parity > 0 { // one of the places is lost, too
			if err := os.Rename(dirs[0], dirs[0]+"-gone"); err != nil {
				t.Fatal(err)
			}
			dirs = dirs[1:]
		}
		before := contents(t, dirs...)

		k, err := ParseKit(kit.Text)
		if err != nil || k.RepoID != made.RepoID || len(k.Destinations) != len(dests) || k.Redundancy != r {
			t.Fatalf("%+v %v", k, err)
		}
		home := t.TempDir()
		b := newApp(t, home)
		ring := &fakeRing{}
		b.secrets.ring = ring
		req := SetupRequest{Destinations: k.Destinations, Redundancy: k.Redundancy, Existing: true, RestoreOnly: true, Passphrase: "not the right words"}
		if _, err := b.Setup(ctx, req); err == nil {
			t.Fatal("opened with a wrong passphrase")
		}
		req.Passphrase, req.RecoveryKey = "", made.RecoveryKey
		got, err := b.Setup(ctx, req)
		if err != nil || got.Snapshots != 2 || got.RepoID != made.RepoID {
			t.Fatal(got, err)
		}
		// Looking around does not load the whole index.
		look, err := b.Repo(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if list, err := look.List(ctx, "latest", "/"); err != nil || len(list) == 0 {
			t.Fatal(list, err)
		}
		if parts, _ := filepath.Glob(filepath.Join(home, "cache", "*", "*", "index", "*")); len(parts) > 0 {
			t.Error("read the index:", parts)
		}
		if parts, _ := filepath.Glob(filepath.Join(home, "cache", "*", "*", "maps", "*")); len(parts) == 0 {
			t.Error("did not use the maps")
		}
		restored(t, b, files)

		// Whatever would change the backup is refused, and nothing runs by itself.
		for name, start := range map[string]func() (*Job, error){
			"backup": func() (*Job, error) { return b.StartBackup("user", false) },
			"prune":  func() (*Job, error) { return b.StartPrune("user", false) },
			"strip":  func() (*Job, error) { return b.StartStrip([]string{"*.txt"}) },
			"move":   func() (*Job, error) { return b.StartMove([]DestinationInput{local("x", t.TempDir())}, Redundancy{}) },
		} {
			if _, err := start(); !errors.Is(err, errRestoreOnly) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if err := b.AddCopy(ctx, local("x", filepath.Join(t.TempDir(), "x"))); !errors.Is(err, errRestoreOnly) {
			t.Error(err)
		}
		rp, err := b.Repo(ctx)
		if err != nil {
			t.Fatal(err)
		}
		snaps, err := rp.Snapshots(ctx)
		if err != nil || len(snaps) != 2 {
			t.Fatal(snaps, err)
		}
		if err := rp.RemoveSnapshots(ctx, []string{snaps[0].ID}); !errors.Is(err, errRestoreOnly) {
			t.Error("deleting:", err)
		}
		if _, _, err := rp.AddRecoveryKey(ctx); !errors.Is(err, errRestoreOnly) {
			t.Error("adding a key:", err)
		}
		if kind := dueJob(b.Config(), b.loadState(), time.Now().Add(1000*time.Hour)); kind != "" {
			t.Error("due:", kind)
		}
		if s, err := b.Status(ctx); err != nil || !s.RestoreOnly || r.Parity == 0 && (!s.Healthy || len(s.Problems) > 0) {
			t.Errorf("%+v %v", s, err)
		}
		c := b.Config()
		c.RestoreOnly, c.Sources = false, []string{src}
		if err := b.UpdateConfig(c); err == nil {
			t.Error("settings turned it into a computer that backs up")
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}

		// It still opens after a restart.
		b = newApp(t, home)
		b.secrets.ring = ring
		restored(t, b, files)
		if after := contents(t, dirs...); !maps.Equal(before, after) {
			t.Errorf("the storage changed: %d files before, %d after", len(before), len(after))
		}
	}
}

func TestFindBackupMakesNothing(t *testing.T) {
	a := newApp(t, t.TempDir())
	dir := filepath.Join(t.TempDir(), "mistyped")
	if ok, err := a.FindBackup(context.Background(), local("d", dir)); ok || err == nil {
		t.Fatal(ok, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the folder was created")
	}
}

// Sign-in details are tried before they go into a kit.
func TestKitSecrets(t *testing.T) {
	src, _ := sources(t)
	a := newApp(t, t.TempDir())
	setup(t, a, src, Redundancy{}, local("disk", filepath.Join(t.TempDir(), "disk")))
	k, err := a.RecoveryKit(context.Background(), map[string]map[string]string{"disk": {"access_key": "abcd"}})
	if err != nil || k.Places[0].Type != "local" || !k.Places[0].HasKey || !k.Places[0].CanWrite {
		t.Fatalf("%+v %v", k, err)
	}

	d := kitData{Repo: "r", Data: 1, Places: []kitPlace{{Name: "cloud", Type: "s3",
		Params: map[string]string{"bucket": "b", "create_bucket": "true"}, Secrets: map[string]string{"access_key": "id", "secret_key": "s3cr3t", "other": "x"}}}}
	code, err := encodeKit(d)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseKit("wrapped:\r\n" + code[:40] + "\r\n  " + code[40:] + " the end.")
	if err != nil {
		t.Fatal(err)
	}
	in := got.Destinations[0]
	if in.Params["bucket"] != "b" || in.Params["create_bucket"] != "" || in.Secrets["secret_key"] != "s3cr3t" || len(in.Secrets) != 2 || len(in.SecretKeys) != 2 {
		t.Fatalf("%+v", in)
	}
}

func TestParseKitRefuses(t *testing.T) {
	pack := func(js string) string {
		var b bytes.Buffer
		z := zlib.NewWriter(&b)
		z.Write([]byte(js))
		z.Close()
		return kitPrefix + base64.RawURLEncoding.EncodeToString(b.Bytes()) + "."
	}
	good := pack(`{"i":"r","d":1,"a":[{"n":"x","y":"local","o":{"path":"/x"}}]}`)
	if _, err := ParseKit(good); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"empty": "", "cut off": good[:len(good)-5], "changed": strings.Replace(good, good[30:34], "AAAA", 1), "not base64": kitPrefix + "???.",
		"no place": pack(`{"d":1}`), "bad layout": pack(`{"d":2,"p":1,"a":[{"n":"x","y":"local"}]}`),
		"unknown kind": pack(`{"d":1,"a":[{"n":"x","y":"future"}]}`),
		"huge":         pack(`{"i":"` + strings.Repeat("a", 1<<20) + `","d":1,"a":[{"n":"x","y":"local"}]}`),
	} {
		if k, err := ParseKit(text); err == nil {
			t.Errorf("%s: %+v", name, k)
		}
	}
	// A code can come from anybody, so it must not name anything to run.
	for _, js := range []string{
		`{"d":1,"a":[{"n":"x","y":"plugin","o":{"command":"calc.exe","args":"[]"},"s":{"config":"{}"}}]}`,
		`{"d":1,"a":[{"n":"x","y":"rclone","o":{"rclone_path":"calc.exe","config_file":"evil","remote":":sftp,ssh=calc:"}}]}`,
		`{"d":1,"a":[{"n":"x","y":"rclone","o":{"remote":"--config=evil"}}]}`,
	} {
		if k, err := ParseKit(pack(js)); err != nil || len(k.Destinations[0].Params)+len(k.Destinations[0].Secrets) != 0 {
			t.Errorf("%s: %+v %v", js, k, err)
		}
	}
	if _, ok := storage.Lookup("rclone"); !ok {
		t.Error("the types are not registered, so this test shows nothing")
	}
}

// The path must draw the same squares as the code.
func TestQRPath(t *testing.T) {
	c, err := qr.Encode("STOWAWAY", qr.M)
	if err != nil {
		t.Fatal(err)
	}
	q, dark := qrCode("STOWAWAY"), 0
	for y := range c.Size {
		for x := range c.Size {
			if c.Black(x, y) {
				dark++
			}
		}
	}
	drawn := 0
	for _, part := range strings.Split(q.Path, "M")[1:] {
		_, rest, _ := strings.Cut(part, "h")
		n := 0
		for _, r := range rest {
			if r < '0' || r > '9' {
				break
			}
			n = n*10 + int(r-'0')
		}
		drawn += n
	}
	if q.Size != c.Size || drawn != dark {
		t.Fatal(q.Size, c.Size, drawn, dark)
	}
	if qrCode(strings.Repeat("x", 5000)) != nil {
		t.Error("a code that is too long")
	}
}
