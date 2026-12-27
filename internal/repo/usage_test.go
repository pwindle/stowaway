package repo

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExcludeGroups(t *testing.T) {
	for goos, cases := range map[string]map[string]string{
		"windows": {
			"/C/Program Files (x86)/Steam/steamapps/common": "games", "/D/SteamLibrary/steamapps/common": "games",
			"/C/Users/a/Saved Games": "", "/C/Users/a/Documents/My Games": "", "/C/Games": "",
			"/C/Users/a/x/model.GGUF": "ai_models", "/C/Users/a/.cache/huggingface": "ai_models", "/C/Users/a/models": "",
			"/C/Users/a/code/node_modules": "build", "/C/Users/a/code/target": "", "/C/Users/a/.chia_keys": "",
			"/C/Users/a/.chia/mainnet/db": "blockchain", "/C/Users/a/.chia/mainnet/wallet": "",
			"/C/VMs/work.vhdx": "disk_images", "/C/Windows": "system", "/C/Users/a/Windows": "", "/C/Program Files": "system",
			"/C/Users/a/AppData/Roaming": "", "/C/Users/a/.ssh": "", "/C/ProgramData": "",
			"/C/Users/a/Downloads/Setup.exe": "installers", "/C/Users/a/Downloads/win.iso": "installers", "/C/Users/a/Downloads/report.pdf": "", "/C/Users/a/Documents/Setup.exe": "program_types", "/C/Users/a/Documents/old.exe.txt": "", "/C/Users/a/x.log": "program_types",
			"/C/Users/a/AppData/Roaming/Slack/Cache": "caches", "/C/Users/a/AppData/Roaming/Slack/Service Worker/CacheStorage": "caches", "/C/Users/a/Pictures/Cache": "",
			"/C/Users/a/AppData/Local/Packages/X/LocalCache": "caches", "/C/Users/a/AppData/Local/Packages/X/LocalState": "", "/C/Users/a/AppData/Roaming/Slack/IndexedDB": "",
		},
		"linux":  {"/usr": "system", "/home/a/usr": "", "/home/a/.ollama/models": "ai_models", "/etc": "", "/home/a/.local/share/Steam/steamapps/common": "games"},
		"darwin": {"/Applications": "system", "/Users/a/Applications": "", "/Library/Application Support": "", "/Users/a/Pictures": ""},
	} {
		for p, want := range cases {
			got := ""
			for _, g := range excludeGroups(goos) {
				e, err := newExcluderFor(goos, BackupOptions{NoDefaultExcludes: true, Excludes: []string{GroupPrefix + g.ID}})
				if err != nil {
					t.Fatal(err)
				}
				hit := func(dir bool) bool {
					why, sift := e.enter(nil, nil, "/nonexistent", p, p[strings.LastIndex(p, "/")+1:], dir)
					return why != "" || sift != nil
				}
				if got == "" && hit(!strings.Contains(p[strings.LastIndex(p, "/"):], ".")) {
					got = g.ID
				}
				// Dotted names above are files except for these.
				if got == "" && strings.Contains(p, "/.") && hit(true) {
					got = g.ID
				}
			}
			if got != want {
				t.Errorf("%s: %s is in group %q, want %q", goos, p, got, want)
			}
		}
	}
	if err := CheckExclude("group:games"); err != nil {
		t.Error(err)
	}
	if err := CheckExclude("group:gmaes"); err == nil || !strings.Contains(err.Error(), "ai_models") {
		t.Error("a misspelt group must be refused and the known ones named:", err)
	}
}

func TestMeasureUsage(t *testing.T) {
	src := t.TempDir()
	for name, n := range map[string]int{
		"docs/a.txt": 100, "docs/deep/b.txt": 50, "big/movie.mkv": 5000, "big/sub/huge.bin": 9000,
		"lm/m.gguf": 700, "code/node_modules/x/y.js": 30, "code/main.go": 7, "skip/me.txt": 1000,
		"code/node_modules/x/m.safetensors": 11,
	} {
		write(t, filepath.Join(src, filepath.FromSlash(name)), make([]byte, n))
	}
	o := BackupOptions{Sources: []string{src}, Excludes: []string{"skip/", "group:ai_models"}}
	u, err := measureBothWays(t, o, 4000)
	if err != nil {
		t.Fatal(err)
	}
	if u.Bytes != 100+50+5000+9000+30+7 || u.Files != 6 {
		t.Errorf("kept %d bytes in %d files", u.Bytes, u.Files)
	}
	got := map[string]int64{}
	for _, g := range u.Groups {
		got[g.ID] = g.Bytes
		if g.LeftOut != (g.ID == "ai_models") || g.Name == "" {
			t.Errorf("%+v", g)
		}
	}
	if got["ai_models"] != 711 || got["build"] != 30 || got["games"] != 0 {
		t.Errorf("groups %v", got)
	}
	if len(u.Folders) != 2 || u.Folders[0].Path != filepath.Join(src, "big", "sub") || u.Folders[0].Bytes != 9000 ||
		u.Folders[1].Path != filepath.Join(src, "big") || u.Folders[1].Bytes != 5000 {
		t.Errorf("folders %+v", u.Folders)
	}
	// It must agree with what a backup does.
	st, err := Scan(ctx, o)
	if err != nil || st.Bytes != u.Bytes || st.Files != u.Files {
		t.Errorf("scan says %+v %v", st, err)
	}
	if runtime.GOOS == "windows" {
		if _, err := MeasureUsage(ctx, BackupOptions{Sources: []string{"relative"}}, 1); err == nil {
			t.Error("a relative path was accepted")
		}
	}
}
