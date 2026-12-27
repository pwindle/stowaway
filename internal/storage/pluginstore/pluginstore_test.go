package pluginstore_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"stowaway/internal/storage"
	_ "stowaway/internal/storage/pluginstore"
	"stowaway/internal/storage/storagetest"
)

// The test binary doubles as the plugin: "<binary> as-plugin".
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "as-plugin":
			testPlugin()
			return
		case "as-grandchild":
			for {
				f, err := os.OpenFile(os.Args[2], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err == nil {
					f.WriteString(".")
					f.Close()
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	os.Exit(m.Run())
}

// testPlugin keeps files in config.root. Keys and prefixes containing
// "boom-<fault>" trigger that fault, so that the same backend can be used
// normally before and after.
func testPlugin() {
	in := bufio.NewReader(os.Stdin)
	var cfg struct {
		Root, Token, Mode string
	}
	send := func(h map[string]any, body []byte) {
		raw, _ := json.Marshal(h)
		os.Stdout.Write(binary.BigEndian.AppendUint32(nil, uint32(len(raw))))
		os.Stdout.Write(raw)
		os.Stdout.Write(body)
	}
	hang := func() { time.Sleep(time.Hour) }
	for {
		var n uint32
		if binary.Read(in, binary.BigEndian, &n) != nil {
			return
		}
		h := make([]byte, n)
		io.ReadFull(in, h)
		var req struct {
			Op, Key, Prefix      string
			Offset, Length, Size int64
			Config               json.RawMessage
		}
		if err := json.Unmarshal(h, &req); err != nil {
			return
		}
		what := req.Key + req.Prefix
		fault := func(name string) bool { return strings.Contains(what, "boom-"+name) }
		if req.Op == "put" && fault("midput") {
			io.CopyN(io.Discard, in, req.Size/2)
			fmt.Fprintln(os.Stderr, "dying mid put")
			os.Exit(3)
		}
		body := make([]byte, req.Size)
		if _, err := io.ReadFull(in, body); err != nil {
			return
		}
		path := filepath.Join(cfg.Root, filepath.FromSlash(req.Key))
		notFound := map[string]any{"ok": false, "code": "not_exist", "error": "nope"}
		switch {
		case fault("garbage"):
			fmt.Println("Traceback: this is not a frame")
			hang()
		case fault("hang"):
			hang()
		case fault("leak"):
			fmt.Fprintf(os.Stderr, "config was %s token=%s\n", strings.Repeat("x", 3000), cfg.Token)
			send(map[string]any{"ok": false, "code": "permanent", "error": "bad token " + cfg.Token}, nil)
		case fault("temporary"):
			send(map[string]any{"ok": false, "code": "temporary", "error": "later"}, nil)
		case req.Op == "init":
			json.Unmarshal(req.Config, &cfg)
			argv, _ := json.Marshal(append(os.Args, os.Environ()...))
			os.WriteFile(filepath.Join(cfg.Root, "..", "argv"), argv, 0o600)
			version := 1
			switch cfg.Mode {
			case "version":
				version = 2
			case "crash-leak":
				fmt.Fprintln(os.Stderr, "cannot log in with "+cfg.Token)
				os.Exit(2)
			case "hang-init":
				hang()
			case "grandchild":
				c := exec.Command(os.Args[0], "as-grandchild", filepath.Join(cfg.Root, "..", "beat"))
				c.Start()
			}
			send(map[string]any{"ok": true, "protocol": version, "name": "test"}, nil)
		case req.Op == "put":
			os.MkdirAll(filepath.Dir(path), 0o700)
			f, _ := os.CreateTemp(filepath.Dir(path), "t*~")
			f.Write(body)
			f.Close()
			if err := os.Rename(f.Name(), path); err != nil {
				os.Remove(f.Name())
				send(map[string]any{"ok": false, "code": "temporary", "error": err.Error()}, nil)
				continue
			}
			send(map[string]any{"ok": true}, nil)
		case req.Op == "get":
			if fault("midget") {
				send(map[string]any{"ok": true, "size": 100, "total": 100}, []byte("half"))
				os.Exit(3)
			}
			if fault("short") { // consistent frame, fewer bytes than asked for
				send(map[string]any{"ok": true, "size": 2, "total": 100}, []byte("ab"))
				continue
			}
			if fault("long") {
				send(map[string]any{"ok": true, "size": req.Length, "total": 100}, make([]byte, req.Length+7))
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				send(notFound, nil)
				continue
			}
			total, length := int64(len(data)), req.Length
			if length < 0 {
				length = total - req.Offset
			}
			if req.Offset < 0 || length < 0 || req.Offset+length > total {
				send(map[string]any{"ok": false, "code": "range", "error": "range"}, nil)
				continue
			}
			send(map[string]any{"ok": true, "size": length, "total": total}, data[req.Offset:req.Offset+length])
		case req.Op == "stat":
			fi, err := os.Stat(path)
			if err != nil || fi.IsDir() {
				send(notFound, nil)
				continue
			}
			send(map[string]any{"ok": true, "info": map[string]any{"size": fi.Size()}}, nil)
		case req.Op == "list":
			if fault("midlist") {
				send(map[string]any{"ok": true, "entries": []any{map[string]any{"key": req.Prefix + "/a", "size": 1}}}, nil)
				os.Exit(3)
			}
			entries := []any{}
			filepath.Walk(cfg.Root, func(p string, fi os.FileInfo, err error) error {
				if err == nil && !fi.IsDir() && !strings.HasSuffix(p, "~") {
					rel, _ := filepath.Rel(cfg.Root, p)
					if k := filepath.ToSlash(rel); strings.HasPrefix(k, req.Prefix) {
						entries = append(entries, map[string]any{"key": k, "size": fi.Size()})
					}
				}
				return nil
			})
			for len(entries) > 2 {
				send(map[string]any{"ok": true, "entries": entries[:2]}, nil)
				entries = entries[2:]
			}
			send(map[string]any{"ok": true, "entries": entries, "done": true}, nil)
		case req.Op == "delete":
			os.Remove(path)
			send(map[string]any{"ok": true}, nil)
		case req.Op == "close":
			send(map[string]any{"ok": true}, nil)
			return
		}
	}
}

const secret = "s3cr3t-token-value"

func config(command string, args []string, obj map[string]any, procs string) storage.Config {
	a, _ := json.Marshal(args)
	c, _ := json.Marshal(obj)
	return storage.Config{
		Type:    "plugin",
		Params:  map[string]string{"command": command, "args": string(a), "processes": procs},
		Secrets: map[string]string{"config": string(c)},
	}
}

func testConfig(t *testing.T, mode, procs string) (storage.Config, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return config(os.Args[0], []string{"as-plugin"}, map[string]any{"root": root, "token": secret, "mode": mode}, procs), dir
}

func openT(t *testing.T, cfg storage.Config) storage.Backend {
	t.Helper()
	b, err := storage.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func TestConformance(t *testing.T) {
	cfg, _ := testConfig(t, "", "4")
	storagetest.Run(t, openT(t, cfg))
}

func TestPythonFolderPlugin(t *testing.T) {
	var python string
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil && exec.Command(p, "-c", "import sys; assert sys.version_info >= (3, 9)").Run() == nil {
			python = p
			break
		}
	}
	if python == "" {
		t.Skip("no Python 3.9+ on PATH")
	}
	script, err := filepath.Abs("../../../examples/plugins/folder.py")
	if err != nil {
		t.Fatal(err)
	}
	storagetest.Run(t, openT(t, config(python, []string{script}, map[string]any{"root": t.TempDir()}, "4")))
}

func TestGoTemplate(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs the Go compiler")
	}
	exe := filepath.Join(t.TempDir(), "go-template")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", exe, "stowaway/examples/plugins/go-template").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	storagetest.Run(t, openT(t, config(exe, nil, map[string]any{"root": t.TempDir()}, "4")))
}

// checkErr requires a retryable failure that does not reveal the secret.
func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	if errors.Is(err, storage.ErrPermanent) || errors.Is(err, storage.ErrNotExist) {
		t.Errorf("error should be retryable: %v", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not mention %q", err, want)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("secret in error: %v", err)
	}
}

func TestFaults(t *testing.T) {
	// One process, so that every later request proves it was replaced.
	cfg, _ := testConfig(t, "", "1")
	b := openT(t, cfg)
	ctx := context.Background()
	healthy := func(t *testing.T) {
		t.Helper()
		if err := b.Put(ctx, "data/ok", []byte("fine")); err != nil {
			t.Fatalf("after the fault: %v", err)
		}
		if got, err := b.Get(ctx, "data/ok", 0, -1); err != nil || string(got) != "fine" {
			t.Fatalf("after the fault: %q %v", got, err)
		}
	}

	t.Run("crash mid-list", func(t *testing.T) {
		n := 0
		err := b.List(ctx, "boom-midlist", func(storage.Info) error { n++; return nil })
		checkErr(t, err, "exit status 3")
		if n != 0 {
			t.Errorf("fn saw %d entries of a broken listing", n)
		}
		healthy(t)
	})
	t.Run("crash mid-get", func(t *testing.T) {
		_, err := b.Get(ctx, "boom-midget", 0, -1)
		checkErr(t, err, "short body")
		healthy(t)
	})
	t.Run("crash mid-put", func(t *testing.T) {
		err := b.Put(ctx, "boom-midput", make([]byte, 4<<20))
		checkErr(t, err, "dying mid put")
		healthy(t)
	})
	t.Run("short body", func(t *testing.T) {
		_, err := b.Get(ctx, "boom-short", 0, 10)
		checkErr(t, err, "protocol violation")
		_, err = b.Get(ctx, "boom-short", 0, -1)
		checkErr(t, err, "protocol violation")
		healthy(t)
	})
	t.Run("long body", func(t *testing.T) {
		data, err := b.Get(ctx, "boom-long", 0, 10)
		// The surplus is noticed here if it arrived with the reply, and
		// otherwise by the next request on this process, which is retried.
		if err != nil {
			checkErr(t, err, "protocol violation")
		} else if len(data) != 10 {
			t.Fatalf("%d bytes", len(data))
		}
		storage.WithRetry(b, storage.RetryOptions{Base: time.Millisecond}).Stat(ctx, "data/ok")
		healthy(t)
	})
	t.Run("garbage", func(t *testing.T) {
		_, err := b.Stat(ctx, "boom-garbage")
		checkErr(t, err, "protocol violation")
		healthy(t)
	})
	for name, call := range map[string]func(context.Context) error{
		"hang on reply": func(c context.Context) error { _, err := b.Stat(c, "boom-hang"); return err },
		"hang on big put": func(c context.Context) error {
			return b.Put(c, "boom-hang", make([]byte, 8<<20))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := call(c)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v", err)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("returned after %s", d)
			}
			healthy(t)
		})
	}
	t.Run("temporary", func(t *testing.T) {
		_, err := b.Stat(ctx, "boom-temporary")
		checkErr(t, err, "later")
	})
	t.Run("secrets", func(t *testing.T) {
		_, err := b.Stat(ctx, "boom-leak")
		if !errors.Is(err, storage.ErrPermanent) {
			t.Fatalf("got %v", err)
		}
		if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[redacted]") {
			t.Errorf("not redacted: %v", err)
		}
		if len(err.Error()) > 3000 {
			t.Errorf("stderr not bounded: %d bytes", len(err.Error()))
		}
		if strings.Contains(b.Location(), secret) {
			t.Error("secret in Location")
		}
	})
}

func TestOpenFailures(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
		permanent  bool
	}{
		{"version", "protocol version 2", true},
		{"crash-leak", "[redacted]", false},
		{"hang-init", "deadline", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg, dir := testConfig(t, tc.mode, "1")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			b, err := storage.Open(ctx, cfg)
			if err == nil {
				b.Close()
				t.Fatal("opened")
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Errorf("error: %v", err)
			}
			if errors.Is(err, storage.ErrPermanent) != tc.permanent {
				t.Errorf("permanent = %v: %v", !tc.permanent, err)
			}
			argv, err := os.ReadFile(filepath.Join(dir, "argv"))
			if err != nil || strings.Contains(string(argv), secret) {
				t.Errorf("secret in argv or environment, or not recorded: %v", err)
			}
		})
	}
	t.Run("bad settings", func(t *testing.T) {
		for _, p := range []map[string]string{
			{"command": "no-such-program-xyz"},
			{"command": os.Args[0], "args": "not json"},
			{"command": os.Args[0], "processes": "0"},
		} {
			_, err := storage.Open(context.Background(), storage.Config{Type: "plugin", Params: p})
			if !errors.Is(err, storage.ErrPermanent) {
				t.Errorf("%v: %v", p, err)
			}
		}
		_, err := storage.Open(context.Background(), storage.Config{Type: "plugin",
			Params: map[string]string{"command": os.Args[0]}, Secrets: map[string]string{"config": `{"k":` + secret}})
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("bad config: %v", err)
		}
	})
}

// Close must take the plugin's own children with it.
func TestCloseKillsTree(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("no process tree support")
	}
	cfg, dir := testConfig(t, "grandchild", "1")
	b := openT(t, cfg)
	beat := filepath.Join(dir, "beat")
	size := func() int64 {
		fi, err := os.Stat(beat)
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	for i := 0; size() == 0; i++ {
		if i > 200 {
			t.Fatal("grandchild never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.Close()
	time.Sleep(200 * time.Millisecond)
	before := size()
	time.Sleep(400 * time.Millisecond)
	if after := size(); after != before {
		t.Errorf("grandchild still running (%d -> %d)", before, after)
	}
	if err := b.Put(context.Background(), "data/x", nil); err == nil {
		t.Error("Put after Close succeeded")
	}
}

func TestCloseAbortsHungRequest(t *testing.T) {
	cfg, _ := testConfig(t, "", "2")
	b := openT(t, cfg)
	res := make(chan error, 1)
	go func() {
		_, err := b.Stat(context.Background(), "boom-hang")
		res <- err
	}()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	b.Close()
	if d := time.Since(start); d > 6*time.Second {
		t.Errorf("Close took %s", d)
	}
	if err := <-res; err == nil {
		t.Error("hung request succeeded")
	}
}
