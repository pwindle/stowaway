package duplicati

import (
	"context"
	"database/sql"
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

// The tables as Duplicati 2 makes them (server schema 14, local schema 25), but
// for the columns and tables that are never read.
const (
	serverSchema = `
CREATE TABLE "Backup" ("ID" INTEGER PRIMARY KEY AUTOINCREMENT, "Name" TEXT NOT NULL, "Description" TEXT NOT NULL DEFAULT '', "Tags" TEXT NOT NULL, "TargetURL" TEXT NOT NULL, "DBPath" TEXT NOT NULL);
CREATE TABLE "Source" ("BackupID" INTEGER NOT NULL, "Path" TEXT NOT NULL);
CREATE TABLE "Filter" ("BackupID" INTEGER NOT NULL, "Order" INTEGER NOT NULL, "Include" INTEGER NOT NULL, "Expression" TEXT NOT NULL);
CREATE TABLE "Metadata" ("BackupID" INTEGER NOT NULL, "Name" TEXT NOT NULL, "Value" TEXT NOT NULL);`
	localSchema = `
CREATE TABLE "Fileset" ("ID" INTEGER PRIMARY KEY, "OperationID" INTEGER NOT NULL, "VolumeID" INTEGER NOT NULL, "IsFullBackup" INTEGER NOT NULL, "Timestamp" INTEGER NOT NULL);
CREATE TABLE "FilesetEntry" ("FilesetID" INTEGER NOT NULL, "FileID" INTEGER NOT NULL, "Lastmodified" INTEGER NOT NULL, CONSTRAINT "FilesetEntry_PK_FilesetIdFileId" PRIMARY KEY ("FilesetID", "FileID")) WITHOUT ROWID;
CREATE TABLE "PathPrefix" ("ID" INTEGER PRIMARY KEY, "Prefix" TEXT NOT NULL);
CREATE TABLE "FileLookup" ("ID" INTEGER PRIMARY KEY, "PrefixID" INTEGER NOT NULL, "Path" TEXT NOT NULL, "BlocksetID" INTEGER NOT NULL, "MetadataID" INTEGER NOT NULL);
CREATE VIEW "File" AS SELECT "A"."ID" AS "ID", "B"."Prefix" || "A"."Path" AS "Path", "A"."BlocksetID" AS "BlocksetID", "A"."MetadataID" AS "MetadataID" FROM "FileLookup" "A", "PathPrefix" "B" WHERE "A"."PrefixID" = "B"."ID";
CREATE TABLE "Blockset" ("ID" INTEGER PRIMARY KEY, "Length" INTEGER NOT NULL, "FullHash" TEXT NOT NULL);`
)

func create(t *testing.T, name, schema string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	run(t, db, `PRAGMA journal_mode=WAL`)
	run(t, db, schema)
	return db
}

func run(t *testing.T, db *sql.DB, text string, args ...any) {
	t.Helper()
	if _, err := db.Exec(text, args...); err != nil {
		t.Fatal(text, err)
	}
}

func addJob(t *testing.T, db *sql.DB, id int, dbPath string, sources []string, filters ...string) {
	t.Helper()
	run(t, db, `INSERT INTO "Backup" ("ID", "Name", "Tags", "TargetURL", "DBPath") VALUES (?, 'mine', '', 's3://bucket?auth-password=hunter2', ?)`, id, dbPath)
	for _, s := range sources {
		run(t, db, `INSERT INTO "Source" VALUES (?, ?)`, id, s)
	}
	for i, f := range filters {
		run(t, db, `INSERT INTO "Filter" VALUES (?, ?, ?, ?)`, id, i, f[0] == '+', f[1:])
	}
}

func there(string) bool { return true }

func files(t *testing.T, dir string) []string {
	var out []string
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out = append(out, e.Name()+string(b))
	}
	return out
}

func TestSettings(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load([]string{dir}, there); !errors.Is(err, ErrNotFound) || !errors.Is(err, backupapp.ErrNotFound) {
		t.Fatal(err)
	}
	root := t.TempDir()
	sep := string(filepath.Separator)
	in := func(p ...string) string { return filepath.Join(append([]string{root}, p...)...) }
	db := create(t, filepath.Join(dir, serverDB), serverSchema)
	addJob(t, db, 1, "a.sqlite", []string{in("docs") + sep, in("docs", "more") + sep, in("gone") + sep, "%NO_SUCH_NAME%" + sep},
		"-*.iso", "-"+in("docs", "tmp")+sep, "-"+in("docs", "old")+sep, "-*"+sep+"node_modules"+sep, "-*"+sep+"Thumbs.db", "-"+in("docs", "x")+sep+"*",
		"-{TemporaryFiles}", `-[.*\.bak]`, "-*", "-*"+sep+"a*b"+sep+"c")
	run(t, db, `INSERT INTO "Metadata" VALUES (1, 'SourceFilesCount', '12'), (1, 'SourceFilesSize', '3456')`)
	db.Close()
	exists := func(p string) bool { return !strings.Contains(p, "gone") && !strings.HasSuffix(p, "old"+sep) }
	before := files(t, dir)
	s, err := Load([]string{t.TempDir(), dir}, exists)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files(t, dir), before) {
		t.Error("reading changed the folder of Duplicati")
	}
	want := []string{"*.iso", in("docs", "tmp") + sep, "node_modules/", "Thumbs.db", in("docs", "x") + sep}
	if !slices.Equal(s.Sources, []string{in("docs")}) || !slices.Equal(s.Excludes, want) || s.Files != 12 || s.Bytes != 3456 {
		t.Errorf("%+v", s)
	}
	notes := strings.Join(s.Notes, "\n")
	for _, w := range []string{in("gone"), "%NO_SUCH_NAME%", "-{TemporaryFiles}", `-[.*\.bak]`, "-*   ", "a*b", "no longer exist were left out: 1."} {
		if !strings.Contains(notes, w) {
			t.Errorf("no note about %s in\n%s", w, notes)
		}
	}
	if strings.Contains(notes, "hunter2") {
		t.Error("a password was read")
	}
	if _, err := repo.NewMatcher(repo.BackupOptions{Sources: s.Sources, Excludes: s.Excludes}); err != nil {
		t.Error(err)
	}
}

// What several backups leave out holds only if it takes nothing from another one.
func TestSeveralBackups(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	sep := string(filepath.Separator)
	docs, pics := filepath.Join(root, "docs"), filepath.Join(root, "pics")
	db := create(t, filepath.Join(dir, serverDB), serverSchema)
	addJob(t, db, 1, "a", []string{docs}, "-*.iso", "-*.tmp", "-"+docs+sep+"a"+sep)
	addJob(t, db, 2, "b", []string{pics, filepath.Join(docs, "a", "b")}, "-*.tmp", "-"+pics+sep+"raw"+sep)
	s, err := Load([]string{dir}, there) // while Duplicati has it open
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Excludes, []string{"*.tmp", pics + sep + "raw" + sep}) || !slices.Equal(s.Sources, []string{docs, pics}) {
		t.Errorf("%+v", s)
	}
}

// Leaving out too much would lose files, so doubtful rules are not translated.
func TestFilters(t *testing.T) {
	sep := string(filepath.Separator)
	abs, _ := filepath.Abs("x")
	for _, c := range []struct{ in, want string }{
		{"+*.jpg -*", ""},
		{"+*.jpg -*.raw", ""},
		{"-*.raw +*.jpg", "*.raw"},
		{"+" + abs + sep + " -*.raw", "!" + abs + sep + " *.raw"},
		{"+" + abs + sep, ""},
		{"-*.*", ""},
		{"-*" + sep + "*", ""},
		{"-*?", ""},
		{"-relative", ""},
		{"-*" + sep + "cache*" + sep, "cache*/"},
		{"-*" + sep + "cache" + sep + "*", "cache/"},
		{"-*cache*", ""},
		{"-*.iso -*.iso", "*.iso"},
		{"-@" + abs, abs},
		{"-" + filepath.VolumeName(abs) + sep + "*", ""},
	} {
		var fs []filter
		for f := range strings.SplitSeq(c.in, " ") {
			fs = append(fs, filter{f[0] == '+', f[1:]})
		}
		got, _ := translate(fs)
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q, want %q", c.in, got, c.want)
		}
	}
}

func TestExpand(t *testing.T) {
	t.Setenv("STOWAWAY_X", t.TempDir())
	home, _ := os.UserHomeDir()
	for in, want := range map[string]string{
		"%HOME%/docs/":     filepath.Join(home, "docs") + string(filepath.Separator),
		"%STOWAWAY_X%/a":   filepath.Join(os.Getenv("STOWAWAY_X"), "a"),
		"/100% sure":       "/100% sure",
		"%STOWAWAY_NONE%/": "",
		"@remote":          "",
	} {
		if got, ok := expand(in); ok != (want != "") || ok && got != want {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
	if runtime.GOOS == "windows" && folderFor("MY_DOCUMENTS") == "" {
		t.Error("the documents folder is not known")
	}
}

func TestHistory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ago := func(days int) int64 { return now.Add(-time.Duration(days) * 24 * time.Hour).Unix() }
	server := create(t, filepath.Join(dir, serverDB), serverSchema)
	addJob(t, server, 1, "a.sqlite", []string{"/d"})
	db := create(t, filepath.Join(dir, "a.sqlite"), localSchema)
	run(t, db, `INSERT INTO "PathPrefix" VALUES (1, '/d/a/'), (2, '/d/skip/')`)
	// 1 to 3 are versions of a file, 4 never changes, 5 only gets other metadata,
	// 6 has the content of 1 under another name, 7 is left out, 8 is a folder, 9 empty.
	run(t, db, `INSERT INTO "Blockset" VALUES (1, 100, 'a'), (2, 200, 'b'), (3, 400, 'c'), (4, 1000, 'd'), (5, 5000, 'e'), (7, 70000, 'g'), (9, 0, 'i')`)
	run(t, db, `INSERT INTO "FileLookup" VALUES (1, 1, 'f', 1, 1), (2, 1, 'f', 2, 1), (3, 1, 'f', 3, 1), (4, 1, 'g', 4, 1), (5, 1, 'h', 5, 1), (50, 1, 'h', 5, 2),
		(6, 1, 'copy', 1, 1), (7, 2, 'x', 7, 1), (8, 1, 'dir/', -100, 1), (9, 1, 'empty', 9, 1)`)
	set := func(id, days, full int, files ...int) {
		run(t, db, `INSERT INTO "Fileset" VALUES (?, 1, 1, ?, ?)`, id, full, ago(days))
		for _, f := range files {
			run(t, db, `INSERT INTO "FilesetEntry" VALUES (?, ?, 0)`, id, f)
		}
	}
	set(1, 100, 1, 1, 4, 5, 7, 8, 9)
	set(2, 60, 1, 2, 6, 4, 50, 7) // the content of 1 lives on in the copy
	set(3, 50, 0, 4)              // stopped early
	set(4, 20, 1, 3, 4, 50)       // 1, 2 and 7 are gone
	set(5, 10, 1, 3, 1, 50)       // 1 is back, 4 is gone
	policies := []repo.Policy{{Last: 1}, {Within: 30 * 24 * time.Hour}, {Within: 15 * 24 * time.Hour}, {}}
	excluded := func(p string) bool { return strings.HasPrefix(p, "/d/skip/") }
	var done, total int64
	check := func() {
		t.Helper()
		h, err := ReadHistory(ctx, []string{dir}, excluded, policies, now, func(d, n int64) { done, total = d, n })
		if err != nil {
			t.Fatal(err)
		}
		if h.Bytes != 5500 || !slices.Equal(h.OldVersions, []int64{0, 1300, 1000, 1300}) || h.MonthBytes != 500 || h.Since.Unix() != ago(100) {
			t.Errorf("%+v", h)
		}
		if len(h.Folders) != 1 || h.Folders[0] != (backupapp.Folder{Path: "/d/a", Bytes: 1300}) {
			t.Errorf("%+v", h.Folders)
		}
		if done == 0 || done != total {
			t.Error(done, total)
		}
	}
	check() // while Duplicati has it open, with the newest part in the -wal file
	// Another backup with the same file does not count twice.
	addJob(t, server, 2, "b.sqlite", []string{"/d"})
	if !HasHistory([]string{dir}) {
		t.Error("no history")
	}
	db.Close()
	b, _ := os.ReadFile(filepath.Join(dir, "a.sqlite"))
	if err := os.WriteFile(filepath.Join(dir, "b.sqlite"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	server.Close()
	before := files(t, dir)
	check()
	if !slices.Equal(files(t, dir), before) {
		t.Error("reading changed the folder of Duplicati")
	}
	// Never in the way of a running backup, and never a result from half a file.
	journal := filepath.Join(dir, "a.sqlite-journal")
	os.WriteFile(journal, []byte("x"), 0o600)
	if _, err := ReadHistory(ctx, []string{dir}, nil, policies, now, nil); !errors.Is(err, ErrBusy) {
		t.Error(err)
	}
	os.Remove(journal)
	os.WriteFile(filepath.Join(dir, "a.sqlite"), []byte("this is not a database, whatever it says"), 0o600)
	if _, err := ReadHistory(ctx, []string{dir}, nil, policies, now, nil); err == nil {
		t.Error("damage was not noticed")
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ReadHistory(gone, []string{dir}, nil, policies, now, nil); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}
