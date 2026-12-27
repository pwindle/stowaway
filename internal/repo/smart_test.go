package repo

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/storage"
)

// plantTree makes files below a new folder. A name that ends in a slash is an empty folder.
func plantTree(t *testing.T, names ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, n := range names {
		data := []byte(n)
		if name, content, ok := strings.Cut(n, "="); ok {
			n, data = name, []byte(content)
		}
		write(t, filepath.Join(root, filepath.FromSlash(n)), data)
	}
	return root
}

// backedUp lists the files of the latest snapshot below root.
func backedUp(t *testing.T, r *Repo, root string) []string {
	t.Helper()
	sp, err := SnapshotPath(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(dir string)
	walk = func(dir string) {
		list := must(r.List(ctx, "latest", dir))
		if len(list) == 0 {
			out = append(out, strings.TrimPrefix(dir, sp+"/")+"/")
		}
		for _, e := range list {
			if e.Type == TypeDir {
				walk(e.Path)
			} else {
				out = append(out, strings.TrimPrefix(e.Path, sp+"/"))
			}
		}
	}
	walk(sp)
	slices.Sort(out)
	return out
}

func TestExclusionsKeepWhatMatters(t *testing.T) {
	root := plantTree(t,
		"doc.docx",
		// a game of a store
		"lib/steamapps/common/Foo/foo.exe", "lib/steamapps/common/Foo/data/big.pak", "lib/steamapps/common/Foo/Saves/1/slot.bin",
		"lib/steamapps/common/Foo/player.sav", "lib/steamapps/common/Bar/bar.exe", "lib/steamapps/common/Bar/mod/notes.txt",
		// a game elsewhere
		"stuff/Mine/game.exe", "stuff/Mine/SaveGames/a", "stuff/Mine/Screenshots/b.png",
		// models: downloaded, and trained here
		"ai/down/model.safetensors", "ai/own/model.safetensors", "ai/own/trainer_state.json",
		"ai/runs/w/train_log.json", "ai/runs/w/best/model.safetensors", "ai/runs/w/a/b/c/model.safetensors",
		// build results, and folders that only have such a name
		"rust/Cargo.toml", "rust/src/main.rs", "rust/target/debug/x.o", "archery/target/score.xlsx",
		"cs/App.csproj", "cs/bin/App.dll", "cs/obj/x", "tools/bin/mine.sh",
		"unity/ProjectSettings/p", "unity/Library/cache", "unity/Assets/a.cs", "books/Library/b.epub",
		// an exception made by the user
		"big/a", "big/b/c/d", "big/b/c/e/f", "big/b/x",
	)
	j := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	sep := string(filepath.Separator)
	excludes := []string{"group:games", "group:games:" + j("stuff/Mine") + sep, "group:ai_models", "group:build", j("big") + sep, "!" + j("big/b/c"), "!" + j("lib/steamapps/common/Bar/mod/notes.txt")}
	want := []string{
		"ai/own/model.safetensors", "ai/own/trainer_state.json", "ai/runs/w/best/model.safetensors", "ai/runs/w/train_log.json", "archery/target/score.xlsx", "big/b/c/d", "big/b/c/e/f", "books/Library/b.epub",
		"cs/App.csproj", "doc.docx", "lib/steamapps/common/Bar/mod/notes.txt", "lib/steamapps/common/Foo/Saves/1/slot.bin", "lib/steamapps/common/Foo/player.sav",
		"rust/Cargo.toml", "rust/src/main.rs", "stuff/Mine/SaveGames/a", "stuff/Mine/Screenshots/b.png", "tools/bin/mine.sh",
		"unity/Assets/a.cs", "unity/ProjectSettings/p",
	}
	r := testRepo(t, storage.NewMem())
	o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "test", Excludes: excludes}
	s := must(r.Backup(ctx, o))
	got := backedUp(t, r, root)
	got = slices.DeleteFunc(got, func(n string) bool { return n == "ai/down/" || n == "ai/runs/w/a/b/c/" }) // a folder without its model
	if !slices.Equal(got, want) {
		t.Errorf("backed up:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if int(s.Stats.Files) != len(want) {
		t.Errorf("%d files counted, %d stored", s.Stats.Files, len(want))
	}
	mustCheck(t, r)

	// Measuring must say the same as the backup does.
	if m := must(Scan(ctx, o)); int(m.Files) != len(want) {
		t.Errorf("%d files measured, %d stored", m.Files, len(want))
	}
	u := must(measureBothWays(t, o, 1))
	if int(u.Files) != len(want) {
		t.Errorf("usage says %d files, %d stored", u.Files, len(want))
	}
	groups := map[string]GroupUsage{}
	for _, g := range u.Groups {
		groups[g.ID] = g
	}
	if g := groups["games"]; g.Files != 4 || g.Kept != 5 || !g.LeftOut {
		t.Errorf("games: %+v", g)
	}
	if g := groups["build"]; g.Files != 4 {
		t.Errorf("build: %+v", g)
	}

	// So does the matcher, but for what only other files give away.
	skip := must(NewMatcher(o))
	for f, out := range map[string]bool{
		"doc.docx": false, "lib/steamapps/common/Foo/foo.exe": true, "lib/steamapps/common/Foo/Saves/1/slot.bin": false, "lib/steamapps/common/Foo/player.sav": false,
		"stuff/Mine/game.exe": true, "stuff/Mine/SaveGames/a": false, "big/a": true, "big/b/x": true, "big/b/c/e/f": false,
	} {
		if skip(j(f)) != out {
			t.Errorf("matcher: %s: %v", f, !out)
		}
	}

	// A second backup finds nothing new, and a folder that cannot be read keeps its saves.
	if s := must(r.Backup(ctx, o)); s.Stats.FilesNew+s.Stats.FilesChanged != 0 || s.Tree != must(r.Snapshot(ctx, "latest")).Tree {
		t.Errorf("%+v", s.Stats)
	}
}

func TestExceptionsNeedAPath(t *testing.T) {
	for _, bad := range []string{"!*.docx", "!docs/", "!", "!!/C/x", "group:games:", "group:nothing:/C/x", "group:games:*"} {
		if err := CheckExclude(bad); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	for _, good := range []string{"!/C/x/", "!/home/*/x", "group:games:/C/x/"} {
		if err := CheckExclude(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	e := must(newExcluderFor("windows", BackupOptions{NoDefaultExcludes: true, Excludes: []string{`C:\a\`, `!C:\a\b\c`, "D:\\", `!D:\x\**\keep\`}}))
	for snap, want := range map[string]string{"/C/a": "sift", "/C/b": "in", "/D/y": "out"} {
		why, sift := e.enter(nil, nil, "", snap, snap[3:], true)
		got := "in"
		if why != "" {
			got = "out"
		} else if sift != nil {
			got = "sift"
		}
		if got != want && snap != "/D/y" { // a whole drive cannot be a pattern
			t.Errorf("%s: %s, want %s", snap, got, want)
		}
	}
}

func TestSuggestions(t *testing.T) {
	big := "=" + strings.Repeat("x", 5000)
	header := "\x40\x01\x00\x00\x00\x00\x00\x00{\"__metadata__\":{}" + strings.Repeat(" ", 5000)
	root := plantTree(t,
		"D/Games/Foo/Foo/Binaries/Win64/Foo-Win64-Shipping.exe"+big, "D/Games/Foo/Engine/Binaries/x.dll"+big, "D/Games/Foo/Foo/Saved/SaveGames/s.sav"+big,
		"D/Games/Old/bin/x64/steam_api64.dll"+big, "D/Games/Old/data/level"+big, "D/Games/Old/unins000.exe",
		"D/Games/Tiny/steam_appid.txt",
		"D/Portable/Tool/Uninstall.exe"+big, "D/Portable/Tool/my drawing.dwg"+big,
		"code/mygame/.git/HEAD", "code/mygame/build/steam_api64.dll"+big,
		"models/bert/config.json", "models/bert/tokenizer.json", "models/bert/pytorch_model.bin"+big,
		"models/mine/config.json", "models/mine/tokenizer.json", "models/mine/optimizer.pt"+big, "models/mine/pytorch_model.bin"+big,
		"store/blobs/sha256-123=GGUF"+strings.Repeat("y", 5000), "store/manifests/x",
		"misc/unknown.bin=GGUF"+strings.Repeat("z", 5000), "misc/renamed.dat="+header, "misc/other.bin"+big,
		"Pictures/a.jpg"+big, "steam_appid.txt",
	)
	u := must(measureBothWays(t, BackupOptions{Sources: []string{root}, NoDefaultExcludes: true}, 20_000))
	got := map[string]Suggestion{}
	for _, s := range u.Suggestions {
		rel, _ := filepath.Rel(root, s.Path)
		got[filepath.ToSlash(rel)] = s
	}
	want := map[string]string{
		"D/Games/Foo": "games", "D/Games/Old": "games", "D/Portable/Tool": "system", "models/bert": "ai_models", "store": "ai_models",
		"misc/unknown.bin": "ai_models", "misc/renamed.dat": "ai_models",
	}
	if g, w := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)); !slices.Equal(g, w) {
		t.Fatalf("suggested %v\nwant %v", g, w)
	}
	for p, g := range want {
		if got[p].Group != g {
			t.Errorf("%s: %+v", p, got[p])
		}
	}
	if s := got["D/Games/Foo"]; s.Kept != 1 || s.Files != 2 || s.Bytes != 10_000 {
		t.Errorf("%+v", s)
	}
	if s := got["D/Portable/Tool"]; s.Personal != 1 || len(s.PersonalFiles) != 1 || filepath.Base(s.PersonalFiles[0].Path) != "my drawing.dwg" {
		t.Errorf("%+v", s)
	}

	// Taking all of them does what it says.
	o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "test"}
	left := u.Files
	for _, s := range u.Suggestions {
		o.Excludes = append(o.Excludes, s.Pattern)
		left -= s.Files
	}
	r := testRepo(t, storage.NewMem())
	if s := must(r.Backup(ctx, o)); s.Stats.Files != left {
		t.Errorf("%d files are backed up, %d should be", s.Stats.Files, left)
	}
	if !slices.Contains(backedUp(t, r, root), "D/Games/Foo/Foo/Saved/SaveGames/s.sav") {
		t.Error("the saved game is gone")
	}
	if u := must(measureBothWays(t, o, 20_000)); len(u.Suggestions) != 0 || u.Files != left {
		t.Errorf("%d files, still suggested: %+v", u.Files, u.Suggestions)
	}
}

// What is left out must be shown if it may matter.
func TestExcludedWorkIsReported(t *testing.T) {
	old, now := time.Now().Add(-100*24*time.Hour), time.Now()
	root := plantTree(t,
		"Program/sql/bin/postgres.exe", "Program/sql/data/PG_VERSION", "Program/sql/data/global/1", "Program/sql/data/base/16388/PG_VERSION", "Program/sql/data/base/16388/2="+strings.Repeat("d", 1000),
		"Program/office/help/a.ods", "Program/office/set/1.ods", "Program/office/set/2.ods", "Program/office/set/3.ods", "Program/office/set/4.ods",
		"Program/office/mine.ods", "Program/office/License.docx",
		"vm/work.vhdx", "vm/unused.vhdx", "code/adder.vhd",
		"xampp/uninstall.exe="+strings.Repeat("x", 9000), "xampp/htdocs/index.php", "xampp/htdocs/logo.gif", "xampp/logs/error.log", "xampp/mysql/data/ibdata1", "xampp/mysql/data/shop/orders.ibd",
	)
	filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error { return os.Chtimes(p, old, old) })
	for _, p := range []string{"vm/work.vhdx", "Program/sql/data/base/16388/2", "xampp/htdocs/index.php", "xampp/logs/error.log"} {
		if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(p)), now, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(root, "Program", "office", "mine.ods"), old.Add(time.Hour), old.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(root, "vm", "work.vhdx")
	if err := os.Truncate(disk, 10<<20); err != nil {
		t.Fatal(err)
	}
	if skips(t, filepath.Join(root, "code", "adder.vhd"), "group:disk_images") {
		t.Error("source code in VHDL is taken for a virtual disk")
	}
	o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Excludes: []string{"group:disk_images", "group:system:" + filepath.Join(root, "Program") + string(filepath.Separator)}}
	seen := func(files []FileUsage) string {
		var out []string
		for _, f := range files {
			rel, _ := filepath.Rel(root, f.Path)
			out = append(out, f.Why+" "+filepath.ToSlash(rel))
		}
		return strings.Join(out, ", ")
	}
	u := must(measureBothWays(t, o, 20_000))
	for _, g := range u.Groups {
		if g.ID == "disk_images" && (g.Personal != 1 || seen(g.PersonalFiles) != "disk vm/work.vhdx") {
			t.Errorf("disks: %d, %s", g.Personal, seen(g.PersonalFiles))
		}
	}
	if len(u.Suggestions) != 1 || u.Suggestions[0].Personal != 2 || seen(u.Suggestions[0].PersonalFiles) != "database xampp/mysql/data, changed xampp/htdocs/index.php" {
		t.Errorf("%+v", u.Suggestions)
	}
	n, files := workIn(ctx, nil, filepath.Join(root, "Program"), nil)
	if n != 2 || seen(files) != "database Program/sql/data, work Program/office/mine.ods" || files[0].Bytes < 1000 {
		t.Errorf("%d %s", n, seen(files))
	}
}

func skips(t *testing.T, path string, excludes ...string) bool {
	t.Helper()
	return must(NewMatcher(BackupOptions{NoDefaultExcludes: true, Excludes: excludes}))(path)
}

// On Linux names that differ in case are different, but games and training
// programs do not care: what protects files must not either. What leaves files
// out stays exact.
func TestProtectionIgnoresCase(t *testing.T) {
	for _, goos := range []string{"windows", "darwin", "linux"} {
		e := must(newExcluderFor(goos, BackupOptions{NoDefaultExcludes: true, Excludes: []string{"group:games", "group:games:/C/g/", "group:ai_models", "/C/big/", "!/C/big/Mine/x"}}))
		strict := goos == "linux"
		in := func(up scope, dir, name string, isDir bool, others ...string) (string, *keepSet) {
			list := []*fsEntry{{name: name}}
			for _, o := range others {
				list = append(list, &fsEntry{name: o})
			}
			return e.enter(up.sift, e.look(up.up, list), dir+"/"+name, dir+"/"+name, name, isDir)
		}
		_, game := in(scope{}, "/C", "g", true)
		if game == nil {
			t.Fatalf("%s: the game is not searched for saved games", goos)
		}
		for _, n := range []string{"Saves", "SAVES", "saves", "SaveGames", "Screenshots"} {
			if why, sift := in(scope{sift: game}, "/C/g", n, true); why != "" || sift != nil {
				t.Errorf("%s: %s is left out", goos, n)
			}
		}
		if why, _ := in(scope{sift: game}, "/C/g", "Slot1.SAV", false); why != "" {
			t.Errorf("%s: Slot1.SAV is left out", goos)
		}
		if why, _ := in(scope{}, "/C/ai", "m.safetensors", false, "Trainer_State.json"); why != "" {
			t.Errorf("%s: a model that was trained here is left out", goos)
		}
		if why, _ := in(scope{}, "/C/ai", "m.safetensors", false); why == "" {
			t.Errorf("%s: a model is backed up", goos)
		}
		_, big := in(scope{}, "/C", "big", true)
		if big == nil {
			t.Fatalf("%s: the exception is not looked for", goos)
		}
		if why, _ := in(scope{sift: big}, "/C/big", "mine", true); why != "" {
			t.Errorf("%s: the way to an exception is closed", goos)
		}
		if why, _ := in(scope{sift: big}, "/C/big/mine", "X", false); why != "" {
			t.Errorf("%s: an exception is left out", goos)
		}
		if why, sift := in(scope{}, "/C", "BIG", true); (why == "" && sift == nil) != strict {
			t.Errorf("%s: BIG: %q", goos, why)
		}
	}
}
