package backblaze

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

const bzinfo = `<?xml version="1.0" encoding="UTF-8" ?>
<bzinfo>
<myidentity online_hostname="pc" bzlogin="someone@example.com" />
<globalexcludes excludefiletypes="iso,vmdk,.sys,sa*fe,safetensors" />
<hard_drives_to_backup><bzvolume bzVolumeGuid="v0" mountPointPath="c:\" /></hard_drives_to_backup>
<do_backup dst_type="bz">
<bzdirfilter dir="c:\users\a\videos\" whichfiles="none" />
<bzdirfilter dir="c:\users\a\videos\family\" whichfiles="all" />
<bzdirfilter dir="c:\windows\" whichfiles="none" />
<bzdirfilter dir="c:\windows\temp\" whichfiles="none" />
<bzdirfilter dir="c:\msocache\" whichfiles="none" />
<bzdirfilter dir="e:\windows\" whichfiles="none" />
<bzdirfilter dir="c:\" whichfiles="all" />
</do_backup>
</bzinfo>`

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "bzinfo.xml"), bzinfo)
	exists := func(p string) bool { return !strings.Contains(p, "msocache") }
	s, err := Load(dir, exists)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Sources, []string{`C:\`}) {
		t.Errorf("sources %q", s.Sources)
	}
	want := []string{`c:\users\a\videos\`, `c:\windows\`, "*.iso", "*.vmdk", "*.sys", "*.safetensors"}
	if !slices.Equal(s.Excludes, want) {
		t.Errorf("excludes %q", s.Excludes)
	}
	if !slices.Equal(s.Own, []string{`c:\users\a\videos\`, "*.safetensors"}) {
		t.Errorf("added by the user: %q", s.Own)
	}
	if len(s.Notes) != 2 || !strings.Contains(s.Notes[0], `videos\family`) || s.Bytes != 0 {
		t.Errorf("%+v", s)
	}
	if strings.Contains(fmt.Sprintf("%+v", s), "example.com") {
		t.Error("the account name leaked")
	}
	write(t, filepath.Join(dir, "bzreports", "bzstat_totalbackup.xml"), `<contents><totals totnumfilesforbackup="12" totnumbytesforbackup="3456" /></contents>`)
	if s, err = Load(dir, exists); err != nil || s.Files != 12 || s.Bytes != 3456 {
		t.Errorf("%+v %v", s, err)
	}
	write(t, filepath.Join(dir, "bzinfo.xml"), "<bzinfo><do_backup>")
	if _, err = Load(dir, exists); err == nil || errors.Is(err, ErrNotFound) {
		t.Error("damaged settings:", err)
	}
}

// log writes one log per day; each entry is "op id chunk size path".
func log(t *testing.T, dir string, day time.Time, entries ...string) {
	var b strings.Builder
	for _, e := range entries {
		var op, id, chunk, size, path string
		fmt.Sscan(e, &op, &id, &chunk, &size, &path)
		fmt.Fprintf(&b, "5\t%s\t---\t%s\tx\tu--\t%016s\t%s\thash\t-\t-\t-\t%s\t%s\n", op, day.Format("20060102150405"), id, chunk, size, path)
	}
	b.WriteString("a line that is cut o")
	write(t, filepath.Join(dir, "bzbackup", "bzdatacenter", "bz_done_"+day.Format("20060102_15")+".dat"), b.String())
}

func TestReadHistory(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	ago := func(days float64) time.Time { return now.Add(-time.Duration(days * 24 * float64(time.Hour))) }
	log(t, dir, ago(400), `+ a1 k0_n00000 1000 C:\u\a.txt`, `+ a2 k0_n00000 7 C:\u\b.txt`, `+ a3 k0_n00000 900 C:\skip\c.bin`)
	log(t, dir, ago(200), `+ a1 k0_n00000 100 C:\u\a.txt`, `+ b1 k1_n00000 10 C:\u\big`, `+ b1 k1_n00001 10 C:\u\big`, `! b1 k1_n00000 20 C:\u\big`)
	log(t, dir, ago(10.5), `+ a1 k0_n00000 2000 C:\u\a.txt`, `+ b1 k1_n00001 11 C:\u\big`)
	log(t, dir, ago(10.4), `+ a1 k0_n00000 3000 C:\u\a.txt`, `+ a3 k0_n00000 900 C:\skip\c.bin`)
	log(t, dir, ago(1), `- b1 k-_n----- 0 C:\u\big`, `= a4 k0_n00000 5 C:\u\same.txt`, `x a2 k0_n00000 7 C:\u\b.txt`)

	day := 24 * time.Hour
	policies := []repo.Policy{
		{Last: 1}, {Within: 5 * day}, {Within: 30 * day}, {Daily: 30}, {}, {Monthly: 24},
	}
	var read, whole int64
	h, err := ReadHistory(context.Background(), dir, func(p string) bool { return strings.HasPrefix(p, `C:\skip\`) }, policies, now, func(done, total int64) {
		if done <= read || done > total {
			t.Errorf("progress %d of %d after %d", done, total, read)
		}
		read, whole = done, total
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.Bytes != 3000 || h.MonthBytes != 2000+3000+11 || !h.Since.Equal(ago(400)) {
		t.Errorf("%+v", h)
	}
	if read == 0 || read != whole || h.LogBytes != whole || !HasHistory(dir) || HasHistory(t.TempDir()) {
		t.Errorf("read %d of %d, %d", read, whole, h.LogBytes)
	}
	want := []int64{
		0,
		10 + 11 + 7, // the large file and b.txt went away yesterday
		100 + 2000 + 10 + 10 + 11 + 7,
		100 + 10 + 10 + 11 + 7, // 2000 existed for two hours around no kept backup
		1000 + 100 + 2000 + 10 + 10 + 11 + 7,
		1000 + 100 + 10 + 10 + 7,
	}
	if !slices.Equal(h.OldVersions, want) {
		t.Errorf("old versions %v, want %v", h.OldVersions, want)
	}
	if len(h.Folders) != 1 || h.Folders[0] != (backupapp.Folder{Path: `C:\u`, Bytes: want[5]}) {
		t.Errorf("folders %+v", h.Folders)
	}

	if _, err := ReadHistory(context.Background(), t.TempDir(), nil, nil, now, nil); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadHistory(ctx, dir, nil, policies, now, nil); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}
