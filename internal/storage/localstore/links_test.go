package localstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"stowaway/internal/storage"
)

// link makes a symbolic link to a folder, or on Windows without the privilege
// for that, a junction.
func link(t *testing.T, target, name string) {
	t.Helper()
	if os.Symlink(target, name) == nil {
		return
	}
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", name, target).CombinedOutput(); err == nil {
			return
		} else {
			t.Skipf("cannot make links: %v %s", err, out)
		}
	}
	t.Skip("cannot make links")
}

func keysOf(t *testing.T, b storage.Backend, prefix string) []string {
	t.Helper()
	var keys []string
	if err := b.List(context.Background(), prefix, func(i storage.Info) error {
		keys = append(keys, i.Key)
		return nil
	}); err != nil {
		t.Fatalf("List(%q): %v", prefix, err)
	}
	slices.Sort(keys)
	return keys
}

func TestListFollowsLinkedFolders(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	for _, name := range []string{"real", "elsewhere"} {
		if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The destination itself is a link, and so is one folder inside it.
	root := filepath.Join(base, "dest")
	link(t, filepath.Join(base, "real"), root)
	b, err := open(ctx, storage.Config{Params: map[string]string{"path": root}})
	if err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(base, "elsewhere"), filepath.Join(root, "data"))
	// A link back up must not make the walk endless.
	link(t, filepath.Join(base, "real"), filepath.Join(root, "loop"))
	for _, k := range []string{"config", "data/00/a"} {
		if err := b.Put(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"config", "data/00/a"}
	if got := keysOf(t, b, ""); !slices.Equal(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}
	for _, p := range []string{"data/", "data/00/"} {
		if got := keysOf(t, b, p); !slices.Equal(got, want[1:]) {
			t.Errorf("List(%q) = %v", p, got)
		}
	}

	// The disk behind the link goes away.
	if err := os.Rename(filepath.Join(base, "elsewhere"), filepath.Join(base, "unplugged")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "data/", "data/00/"} {
		if err := b.List(ctx, p, func(storage.Info) error { return nil }); err == nil {
			t.Errorf("List(%q) succeeded with a folder unreachable", p)
		}
	}
	if _, err := b.Get(ctx, "data/00/a", 0, -1); err == nil || errors.Is(err, storage.ErrNotExist) {
		t.Errorf("Get: %v", err)
	}
	if _, err := b.Stat(ctx, "data/00/a"); err == nil || errors.Is(err, storage.ErrNotExist) {
		t.Errorf("Stat: %v", err)
	}
}
