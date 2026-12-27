package repo

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"stowaway/internal/storage"
)

func TestStrip(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	now := time.Now()
	r.now, r.storageTime = func() time.Time { return now }, func() time.Time { return now }
	root := plantTree(t, "docs/report.docx", "lib/steamapps/common/Foo/foo.exe", "lib/steamapps/common/Foo/Saves/slot")
	big := filepath.Join(root, "lib", "steamapps", "common", "Foo", "big.pak")
	write(t, big, random(3<<20, 1))
	write(t, filepath.Join(root, "docs", "copy.bin"), random(1<<20, 2))
	write(t, filepath.Join(root, "lib", "steamapps", "common", "Foo", "copy.bin"), random(1<<20, 2))
	o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}
	first := must(r.Backup(ctx, o))
	if err := r.Pin(ctx, first.ID, true); err != nil {
		t.Fatal(err)
	}
	other := must(r.Backup(ctx, BackupOptions{Sources: []string{filepath.Join(root, "docs")}, NoDefaultExcludes: true, Host: "b"}))
	now = now.Add(time.Hour)
	write(t, filepath.Join(root, "docs", "new.docx"), []byte("new"))
	second := must(r.Backup(ctx, o))

	games := []string{"group:games"}
	plan := must(r.Strip(ctx, StripOptions{Excludes: games, Host: "a", DryRun: true}))
	if plan.Snapshots != 2 || plan.Files != 3 || plan.Bytes < 3<<20 || plan.Bytes > 3<<20+100_000 {
		t.Fatalf("%+v", plan) // copy.bin is needed by docs; every blob takes 41 bytes more, and listings count too
	}
	if len(must(r.Snapshots(ctx))) != 3 {
		t.Fatal("a preview changed something")
	}
	done := must(r.Strip(ctx, StripOptions{Excludes: games, Host: "a"}))
	if *done != *plan {
		t.Errorf("%+v was promised, %+v done", plan, done)
	}
	snaps := must(r.Snapshots(ctx))
	if len(snaps) != 3 || snaps[0].Stats.Files != 4 || snaps[0].Stats.Sources[0].Files != 4 || !snaps[0].Time.Equal(second.Time) || !slices.Contains(snaps[0].Excludes, "group:games") {
		t.Fatalf("%+v", snaps[0])
	}
	pinned := 0
	for _, s := range snaps {
		if s.Pinned && s.Time.Equal(first.Time) {
			pinned++
		}
	}
	if pinned != 1 || must(r.Snapshot(ctx, other.ID)).Tree != other.Tree {
		t.Error("the pin is gone, or another computer was touched")
	}
	if got := backedUp(t, r, root); strings.Join(got, " ") != "docs/copy.bin docs/new.docx docs/report.docx lib/steamapps/common/Foo/Saves/slot" {
		t.Errorf("%v", got)
	}
	mustCheck(t, r)
	if again := must(r.Strip(ctx, StripOptions{Excludes: games, Host: "a"})); again.Snapshots != 0 || again.Bytes != 0 {
		t.Errorf("%+v", again)
	}

	// The next backup continues from it.
	o.Excludes = games
	if s := must(r.Backup(ctx, o)); s.Stats.FilesNew+s.Stats.FilesChanged != 0 || s.Tree != snaps[0].Tree {
		t.Errorf("%+v", s.Stats)
	}

	// It can be undone within the grace period, even after a prune.
	now = now.Add(5 * 24 * time.Hour)
	must(r.Prune(ctx, PruneOptions{}))
	list := must(r.RemovedSnapshots(ctx, 0))
	if len(list) != 2 || !list[0].Replaced {
		t.Fatalf("%+v", list)
	}
	if err := r.RestoreRemoved(ctx, []string{second.ID}); err != nil {
		t.Fatal(err)
	}
	if got := backedUp(t, r, root); !slices.Contains(got, "docs/new.docx") {
		t.Errorf("%v", got)
	}
	if _, err := r.Snapshot(ctx, snaps[0].ID); err == nil {
		t.Error("both the backup and what replaced it are there")
	}
	mustCheck(t, r)
	must(r.Strip(ctx, StripOptions{Excludes: games, Host: "a"}))

	// In the end the space is free.
	for range 3 {
		now = now.Add(8 * 24 * time.Hour)
		must(r.Prune(ctx, PruneOptions{}))
	}
	if st := must(r.Stats(ctx)); st.UniqueBytes > 2<<20 {
		t.Errorf("%+v", st)
	}
	mustCheck(t, r)
}

func TestStripLeavesSourcesAlone(t *testing.T) {
	root := plantTree(t, "node_modules/x/keep.txt", "node_modules/x/node_modules/y/drop.txt")
	r := testRepo(t, storage.NewMem())
	src := filepath.Join(root, "node_modules", "x")
	o := BackupOptions{Sources: []string{src}, NoDefaultExcludes: true, Host: "a"}
	must(r.Backup(ctx, o))
	must(r.Strip(ctx, StripOptions{Excludes: []string{"node_modules/"}, Host: "a"}))
	if got := backedUp(t, r, src); len(got) != 1 || got[0] != "keep.txt" {
		t.Errorf("%v", got)
	}
	// The backup itself decides alike.
	o.Excludes = []string{"node_modules/"}
	tree := must(r.Snapshot(ctx, "latest")).Tree
	if s := must(r.Backup(ctx, o)); s.Tree != tree {
		t.Error("the backup holds something else")
	}
	if _, err := r.Strip(ctx, StripOptions{Excludes: []string{"*.txt"}, Host: "a"}); err == nil {
		t.Error("nothing is left, and nobody minds")
	}
	if len(must(r.Snapshots(ctx))) != 2 {
		t.Error("a refused strip changed something")
	}
}

func TestHistoryUsage(t *testing.T) {
	r := testRepo(t, storage.NewMem())
	now := time.Now()
	r.now, r.storageTime = func() time.Time { return now }, func() time.Time { return now }
	root := plantTree(t, "docs/a.txt")
	put := func(name string, n int, seed int) {
		write(t, filepath.Join(root, filepath.FromSlash(name)), random(n, uint64(seed)))
	}
	put("old/video.mp4", 2<<20, 1000)
	for i := range 5 {
		put("vm/disk.vhdx", 1<<20, i)
		for j := range 8 {
			put("db/base/"+string(rune('a'+j)), 10_000, 10+10*i+j)
		}
		must(r.Backup(ctx, BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}))
		now = now.Add(time.Hour)
		if i == 0 {
			if err := os.Remove(filepath.Join(root, "old", "video.mp4")); err != nil {
				t.Fatal(err)
			}
		}
	}
	u := must(r.HistoryUsage(ctx, "a"))
	if u.Snapshots != 5 || u.OldBytes < 6<<20 || u.OldBytes > 7<<20 || u.Bytes < 1<<20 || u.Bytes > 2<<20 || len(u.Items) != 3 {
		t.Fatalf("%+v", u)
	}
	at := func(i int, p string) HistoryItem {
		it := u.Items[i]
		if it.Path != filepath.Join(root, filepath.FromSlash(p)) {
			t.Fatalf("%d is %+v, want %s", i, it, p)
		}
		return it
	}
	if it := at(0, "vm/disk.vhdx"); it.Versions != 4 || it.Bytes < 4<<20 || it.Gone || it.Dir {
		t.Errorf("%+v", it)
	}
	if it := at(1, "old/video.mp4"); it.Versions != 1 || !it.Gone {
		t.Errorf("%+v", it)
	}
	if it := at(2, "db/base"); it.Versions != 4 || it.Files != 8 || !it.Dir || it.Gone {
		t.Errorf("%+v", it)
	}
	if u := must(r.HistoryUsage(ctx, "b")); len(u.Items) != 0 || u.OldBytes == 0 {
		t.Errorf("%+v", u)
	}
}

// A computer dies in Strip after the record is written and before the old
// snapshot is deleted. Somebody deletes that one later, and wants it back: the
// one that was made from it has nothing to do with this and must stay.
func TestUndoAfterInterruptedStrip(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	root := plantTree(t, "a.txt", "big/b.txt")
	old := must(r.Backup(ctx, BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}))
	object := must(m.Get(ctx, "snapshots/"+old.ID, 0, -1))
	must(r.Strip(ctx, StripOptions{Excludes: []string{"big/"}, Host: "a"}))
	names := must(r.listNames(ctx, "removed"))
	if len(names) != 1 {
		t.Fatal(names)
	}
	record := must(m.Get(ctx, "removed/"+names[0], 0, -1))
	made := must(r.Snapshots(ctx))
	if len(made) != 1 || made[0].ID == old.ID {
		t.Fatal(made)
	}
	put := func(key string, b []byte) {
		t.Helper()
		if err := m.Put(ctx, key, b); err != nil {
			t.Fatal(err)
		}
	}
	put("snapshots/"+old.ID, object)
	for i := range 8 { // the order in which records are read is random
		r.now = at(time.Duration(i+1) * time.Minute)
		if n := len(must(r.Snapshots(ctx))); n != 2 {
			t.Fatalf("%d snapshots", n)
		}
		if err := r.RemoveSnapshots(ctx, []string{old.ID}); err != nil {
			t.Fatal(err)
		}
		put("removed/"+names[0], record)
		list := must(r.RemovedSnapshots(ctx, 0))
		if len(list) != 1 || list[0].Snapshot.ID != old.ID || list[0].Replaced {
			t.Fatalf("%+v", list)
		}
		if err := r.RestoreRemoved(ctx, []string{old.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(must(r.Snapshots(ctx))); n != 2 {
		t.Fatalf("%d snapshots", n)
	}
}

// After an interrupted Strip two snapshots have the same date. The next backup
// has to build on the one that has more: it may need the last version of a file
// that cannot be read now.
func TestBackupAfterInterruptedStrip(t *testing.T) {
	for range 6 { // IDs are random, and so is their order
		m := storage.NewMem()
		r := testRepo(t, m)
		root := plantTree(t, "a.txt", "mail.pst")
		o := BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}
		old := must(r.Backup(ctx, o))
		object := must(m.Get(ctx, "snapshots/"+old.ID, 0, -1))
		must(r.Strip(ctx, StripOptions{Excludes: []string{"mail.pst"}, Host: "a"}))
		if err := m.Put(ctx, "snapshots/"+old.ID, object); err != nil {
			t.Fatal(err)
		}
		mail := filepath.Join(root, "mail.pst")
		write(t, mail, []byte("a new version"))
		unlock := locked(t, mail)
		must(r.Backup(ctx, o))
		unlock()
		if got := backedUp(t, r, root); !slices.Equal(got, []string{"a.txt", "mail.pst"}) {
			t.Fatalf("the newest backup has %v", got)
		}
		// A policy that keeps one of the two keeps the one with more.
		snaps := must(r.Snapshots(ctx))
		if len(snaps) != 3 || snaps[1].ID != old.ID {
			t.Fatalf("%+v", snaps)
		}
	}
}

// A backup that is kept for good must stay so when a second Strip finds that
// the first one, which was interrupted, had already made its replacement.
func TestPinSurvivesInterruptedStrip(t *testing.T) {
	m := storage.NewMem()
	r := testRepo(t, m)
	root := plantTree(t, "a.txt", "big/b.txt")
	old := must(r.Backup(ctx, BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}))
	object := must(m.Get(ctx, "snapshots/"+old.ID, 0, -1))
	o := StripOptions{Excludes: []string{"big/"}, Host: "a"}
	must(r.Strip(ctx, o))
	twin := must(r.Snapshots(ctx))[0]
	if err := m.Put(ctx, "snapshots/"+old.ID, object); err != nil {
		t.Fatal(err)
	}
	if err := r.Pin(ctx, old.ID, true); err != nil {
		t.Fatal(err)
	}
	must(r.Strip(ctx, o))
	snaps := must(r.Snapshots(ctx))
	if len(snaps) != 1 || snaps[0].ID != twin.ID || !snaps[0].Pinned {
		t.Fatalf("%+v", snaps)
	}
	for range 2 {
		must(r.Backup(ctx, BackupOptions{Sources: []string{root}, NoDefaultExcludes: true, Host: "a"}))
	}
	must(r.Forget(ctx, Policy{Last: 1}, ForgetOptions{Host: "a"}))
	if got := must(r.Snapshots(ctx)); len(got) != 2 || got[1].ID != twin.ID {
		t.Errorf("%+v", got)
	}
}
