package rclonestore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"stowaway/internal/storage"
	_ "stowaway/internal/storage/rclonestore"
	"stowaway/internal/storage/storagetest"
)

// With fakeEnv set, the test binary acts as rclone, storing files under that
// directory. It accepts only the command lines the backend is meant to use.
const (
	fakeEnv = "STOWAWAY_FAKE_RCLONE"
	modeEnv = "STOWAWAY_FAKE_MODE"
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeEnv); dir != "" {
		os.Exit(fakeRclone(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fail(code int, msg string) int {
	fmt.Fprintln(os.Stderr, msg)
	return code
}

var allowed = map[string][]string{
	"lsjson":     {"--stat", "--recursive", "--files-only", "--no-mimetype", "--no-modtime", "--use-server-modtime"},
	"cat":        {"--offset", "--count"},
	"copyto":     {"--ignore-times", "--no-traverse", "--error-on-no-transfer", "--partial-suffix"},
	"deletefile": {},
}

func fakeRclone(dir string, args []string) int {
	log, _ := os.OpenFile(filepath.Join(dir, "log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	line, _ := json.Marshal(args)
	log.Write(append(line, '\n'))
	log.Close()
	if os.Getenv("RCLONE_DRY_RUN") != "" {
		return fail(1, "dry run leaked through")
	}

	sep := slices.Index(args, "--")
	if sep < 0 || allowed[args[0]] == nil && args[0] != "deletefile" {
		return fail(2, "bad command line")
	}
	command, pos := args[0], args[sep+1:]
	flags := map[string]string{}
	for _, f := range args[1:sep] {
		name, value, _ := strings.Cut(f, "=")
		if !slices.Contains(allowed[command], name) && !slices.Contains([]string{"--ask-password", "--retries", "--config"}, name) {
			return fail(2, "unknown flag "+name)
		}
		flags[name] = value
	}
	path := func(remote string) string {
		p, ok := strings.CutPrefix(remote, "fake:")
		if !ok {
			return ""
		}
		return filepath.Join(dir, "store", filepath.FromSlash(p))
	}
	mode := os.Getenv(modeEnv)
	switch mode {
	case "fatal":
		return fail(7, "account suspended")
	case "hang-" + command:
		time.Sleep(time.Hour)
	}
	want := 1
	if command == "copyto" {
		want = 2
	}
	if len(pos) != want || path(pos[want-1]) == "" {
		return fail(1, "didn't find section in config file")
	}
	target := path(pos[want-1])

	type item struct {
		Path, Name, ModTime string
		Size                int64
		IsDir               bool
	}
	_, stat := flags["--stat"]
	switch {
	case command == "lsjson" && stat:
		fi, err := os.Stat(target)
		_, filesOnly := flags["--files-only"]
		if err != nil || fi.IsDir() && filesOnly {
			fmt.Println("null")
			return 0
		}
		json.NewEncoder(os.Stdout).Encode(item{Name: fi.Name(), Size: fi.Size(), IsDir: fi.IsDir(), ModTime: fi.ModTime().Format(time.RFC3339Nano)})
	case command == "lsjson":
		if _, err := os.Stat(target); err != nil {
			fmt.Println("[")
			return fail(3, "directory not found")
		}
		fmt.Println("[")
		n := 0
		filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(target, p)
			if n > 0 {
				fmt.Println(",")
			}
			n++
			raw, _ := json.Marshal(item{Path: filepath.ToSlash(rel), Name: d.Name(), Size: fi.Size(), ModTime: fi.ModTime().Format(time.RFC3339Nano)})
			os.Stdout.Write(raw)
			return nil
		})
		switch mode {
		case "list-truncated":
			return 0
		case "list-error":
			fmt.Println("\n]")
			return fail(1, "error listing subfolder")
		case "list-gone":
			return fail(3, "directory not found")
		}
		fmt.Println("\n]")
	case command == "cat":
		data, err := os.ReadFile(target)
		if err != nil {
			return 0 // as on bucket remotes: empty output, success
		}
		off, _ := strconv.ParseInt(flags["--offset"], 10, 64)
		n, _ := strconv.ParseInt(flags["--count"], 10, 64)
		data = data[off:min(off+n, int64(len(data)))]
		if mode == "cat-short" {
			data = data[:len(data)/2]
		}
		os.Stdout.Write(data)
	case command == "copyto":
		data, err := os.ReadFile(pos[0])
		if err != nil {
			return fail(3, err.Error())
		}
		os.MkdirAll(filepath.Dir(target), 0o700)
		f, err := os.CreateTemp(filepath.Dir(target), "x.*"+flags["--partial-suffix"])
		if err != nil {
			return fail(5, err.Error())
		}
		f.Write(data)
		f.Close()
		if err := os.Rename(f.Name(), target); err != nil {
			os.Remove(f.Name())
			return fail(5, err.Error())
		}
	case command == "deletefile":
		if err := os.Remove(target); err != nil {
			return fail(4, "object not found")
		}
	}
	return 0
}

func setup(t *testing.T) (storage.Config, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "store"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeEnv, dir)
	t.Setenv(modeEnv, "")
	t.Setenv("RCLONE_DRY_RUN", "true")
	return storage.Config{Type: "rclone", Params: map[string]string{"remote": "fake:", "rclone_path": os.Args[0]}}, dir
}

func open(t *testing.T, cfg storage.Config) storage.Backend {
	t.Helper()
	b, err := storage.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func TestConformance(t *testing.T) {
	for _, remote := range []string{"fake:", "fake:backups/sub"} {
		t.Run(remote, func(t *testing.T) {
			cfg, dir := setup(t)
			cfg.Params["remote"] = remote
			cfg.Params["config_file"] = filepath.Join(dir, "rclone.conf")
			os.WriteFile(cfg.Params["config_file"], nil, 0o600)
			storagetest.Run(t, open(t, cfg))
		})
	}
}

func TestFaults(t *testing.T) {
	cfg, dir := setup(t)
	b := open(t, cfg)
	ctx := context.Background()
	if err := b.Put(ctx, "data/a", []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	// A leftover partial upload is not an object.
	os.WriteFile(filepath.Join(dir, "store", "data", "b.12345678.stwpart"), []byte("x"), 0o600)
	list := func() (n int, err error) {
		err = b.List(ctx, "data/", func(storage.Info) error { n++; return nil })
		return n, err
	}
	if n, err := list(); n != 1 || err != nil {
		t.Fatalf("list: %d %v", n, err)
	}
	for _, mode := range []string{"list-truncated", "list-error", "list-gone"} {
		t.Setenv(modeEnv, mode)
		if n, err := list(); err == nil || n != 0 || errors.Is(err, storage.ErrPermanent) {
			t.Errorf("%s: %d entries, err %v", mode, n, err)
		}
	}
	t.Setenv(modeEnv, "cat-short")
	if got, err := b.Get(ctx, "data/a", 0, -1); err == nil || errors.Is(err, storage.ErrPermanent) {
		t.Errorf("short cat: %q %v", got, err)
	}
	t.Setenv(modeEnv, "fatal")
	if _, err := b.Stat(ctx, "data/a"); !errors.Is(err, storage.ErrPermanent) {
		t.Errorf("fatal: %v", err)
	}
	if err := b.Delete(ctx, "data/a"); !errors.Is(err, storage.ErrPermanent) {
		t.Errorf("fatal delete: %v", err)
	}
	for _, command := range []string{"lsjson", "copyto"} {
		t.Setenv(modeEnv, "hang-"+command)
		c, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		start := time.Now()
		var err error
		if command == "copyto" {
			err = b.Put(c, "data/c", []byte("x"))
		} else {
			_, err = b.Stat(c, "data/a")
		}
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 4*time.Second {
			t.Errorf("hang %s: %v after %s", command, err, time.Since(start))
		}
	}
	if m, _ := filepath.Glob(filepath.Join(os.TempDir(), "stowaway-rclone-*")); len(m) != 0 {
		t.Errorf("temporary files left: %v", m)
	}
}

func TestOpen(t *testing.T) {
	cfg, _ := setup(t)

	missing := cfg
	missing.Params = map[string]string{"remote": "fake:", "rclone_path": "no-such-rclone-xyz"}
	_, err := storage.Open(context.Background(), missing)
	if !errors.Is(err, storage.ErrPermanent) || !strings.Contains(err.Error(), "https://rclone.org") {
		t.Errorf("missing rclone: %v", err)
	}
	for _, remote := range []string{"nocolon", "-x:", "unknown:path"} {
		cfg.Params["remote"] = remote
		if _, err := storage.Open(context.Background(), cfg); !errors.Is(err, storage.ErrPermanent) {
			t.Errorf("%s: %v", remote, err)
		}
	}
	cfg.Params["remote"] = "fake:"
	if got := open(t, cfg).Location(); got != "rclone fake:" {
		t.Errorf("Location = %q", got)
	}
}
