package filehistory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

func write(t *testing.T, name string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(strings.Repeat("x", size)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// config is laid out like a real one.
func writeConfig(t *testing.T, dir, name, body string) {
	t.Helper()
	text := "\ufeff" + `<?xml version="1.0" encoding="UTF-8"?><DataProtectionUserConfig SchemaVersion="1"><UserName>me</UserName><PCName>PC</PCName>` + body +
		`<RetentionPolicies><RetentionPolicyType>NO LIMIT</RetentionPolicyType></RetentionPolicies></DataProtectionUserConfig>`
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettings(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	if _, err := Load(dir, nil); !errors.Is(err, backupapp.ErrNotFound) {
		t.Fatal(err)
	}
	in := func(p string) string { return filepath.Join(root, p) }
	exists := func(p string) bool { return !strings.Contains(p, "gone") }
	os.WriteFile(filepath.Join(dir, "Config1.xml"), []byte("<half"), 0o600)
	if _, err := Load(dir, exists); err == nil || errors.Is(err, backupapp.ErrNotFound) {
		t.Fatal(err)
	}
	// The second copy counts if the first is damaged.
	writeConfig(t, dir, "Config2.xml", `<Library><LibraryName>*guid</LibraryName><Folder>`+in("Music")+`</Folder><Folder>`+in("gone")+`</Folder></Library>`+
		`<Library><LibraryName>Left out</LibraryName><Folder>`+in("Videos")+`</Folder></Library>`+
		`<UserFolder>`+in("Desktop")+`</UserFolder><UserFolder>`+in("Music")+`</UserFolder><UserFolder>`+in(filepath.Join("Desktop", "a"))+`</UserFolder>`+
		`<FolderExclude>`+in(filepath.Join("Desktop", "tmp"))+`</FolderExclude><FolderExclude>`+in("elsewhere")+`</FolderExclude><LibraryExclude>Left out</LibraryExclude>`)
	s, err := Load(dir, exists)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Sources, []string{in("Music"), in("Desktop")}) || !slices.Equal(s.Excludes, []string{in(filepath.Join("Desktop", "tmp")) + string(filepath.Separator)}) || len(s.Notes) != 1 {
		t.Errorf("%+v", s)
	}
}

func TestOriginal(t *testing.T) {
	for in, want := range map[string]string{
		"letter (2026_05_04 10_00_01 UTC).docx": "letter.docx",
		"a.tar (2026_05_04 10_00_01 UTC).gz":    "a.tar.gz",
		"noext (2026_05_04 10_00_01 UTC)":       "noext",
		"trip (2024).jpg":                       "",
		"x (2026_15_04 10_00_01 UTC).txt":       "",
	} {
		got, _, ok := original(in)
		if ok != (want != "") || ok && got != want {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
}

func TestHistory(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the paths are those of Windows")
	}
	ctx := context.Background()
	dir, target, user := t.TempDir(), t.TempDir(), t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	policies := []repo.Policy{{Last: 1}, {Within: 30 * 24 * time.Hour}, {}}
	conf := func(url string) {
		writeConfig(t, dir, "Config1.xml", `<Target><TargetName>Volume</TargetName><TargetUrl>`+url+`</TargetUrl><TargetVolumePath>`+target+`\</TargetVolumePath><TargetBackupStorePath>me\PC\Data</TargetBackupStorePath></Target>`)
	}
	conf(target + `\`)
	if _, err := ReadHistory(ctx, dir, nil, policies, now, nil); !errors.Is(err, ErrNoDrive) {
		t.Fatal(err)
	}
	data := filepath.Join(target, "FileHistory", "me", "PC", "Data")
	place := filepath.Join(data, user[:1], user[3:])
	stored := func(name string, days, size int) {
		ext := filepath.Ext(name)
		at := now.Add(-time.Duration(days) * 24 * time.Hour).Format("2006_01_02 15_04_05")
		write(t, filepath.Join(place, strings.TrimSuffix(name, ext)+" ("+at+" UTC)"+ext), size)
	}
	stored(`docs\a.txt`, 100, 1)
	stored(`docs\A.txt`, 50, 10) // replaced 20 days ago
	stored(`docs\a.txt`, 20, 100)
	stored(`docs\deleted.txt`, 90, 1000)
	stored(`skip\b.bin`, 90, 20000)
	stored(`skip\b.bin`, 10, 20000)
	write(t, filepath.Join(user, "docs", "a.txt"), 100)
	write(t, filepath.Join(data, "$OF", "1", "long (2026_01_01 00_00_00 UTC).txt"), 7)
	excluded := func(p string) bool { return strings.HasPrefix(p, filepath.Join(user, "skip")) }
	for _, url := range []string{target + `\`, `Q:\none\`} { // also when the drive has another letter
		conf(url)
		h, err := ReadHistory(ctx, dir, excluded, policies, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		if h.Bytes != 107 || !slices.Equal(h.OldVersions, []int64{0, 1010, 1011}) || h.MonthBytes != 100 || h.LogBytes != 41118 {
			t.Errorf("%+v", h)
		}
		if h.Since.Format("2006-01-02") != "2026-01-01" || len(h.Folders) != 1 || h.Folders[0].Bytes != 1011 {
			t.Errorf("%+v", h)
		}
	}
	// A settings file cannot point outside its drive.
	writeConfig(t, dir, "Config1.xml", `<Target><TargetUrl>`+target+`\</TargetUrl><TargetBackupStorePath>..\..\x</TargetBackupStorePath></Target>`)
	if _, err := Store(dir); !errors.Is(err, ErrNoDrive) {
		t.Error(err)
	}
}
