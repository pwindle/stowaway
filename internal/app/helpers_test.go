package app

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"stowaway/internal/crypto"
	_ "stowaway/internal/storage/localstore"
)

const passphrase = "correct horse battery staple waffle"

func TestMain(m *testing.M) {
	os.Setenv("STOWAWAY_SECRETS", "file") // never touch the real keychain
	os.Exit(m.Run())
}

// fakeRing is a keychain with the size limit of the Windows one.
type fakeRing struct {
	mu      sync.Mutex
	m       map[string]string
	failSet func(user string) error
}

func (f *fakeRing) Set(user, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(value) > 2560 {
		return errors.New("too big")
	}
	if f.failSet != nil {
		if err := f.failSet(user); err != nil {
			return err
		}
	}
	if f.m == nil {
		f.m = map[string]string{}
	}
	f.m[user] = value
	return nil
}

func (f *fakeRing) Get(user string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[user]
	if !ok {
		return "", errNoSecret
	}
	return v, nil
}

func (f *fakeRing) Delete(user string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, user)
	return nil
}

type fakeAuto struct{ on bool }

func (f *fakeAuto) Enabled() (bool, error)         { return f.on, nil }
func (f *fakeAuto) Set(on bool, _, _ string) error { f.on = on; return nil }

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) After(time.Duration) <-chan time.Time { return nil }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newApp(t *testing.T, home string) *App {
	t.Helper()
	a, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	a.auto = &fakeAuto{}
	a.onAC = func() bool { return true }
	a.kdf = crypto.KDF{Name: "argon2id", Time: 1, MemoryKiB: 64, Threads: 1}
	a.sched.jitter = func() time.Duration { return 0 }
	t.Cleanup(func() { a.Close() })
	return a
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func sources(t *testing.T) (string, map[string][]byte) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "docs")
	files := map[string][]byte{"a.txt": []byte("hello"), "sub/b.bin": make([]byte, 3<<20)}
	r := rand.NewChaCha8([32]byte{1})
	r.Read(files["sub/b.bin"])
	for name, data := range files {
		write(t, filepath.Join(dir, name), data)
	}
	return dir, files
}

func local(name, path string) DestinationInput {
	return DestinationInput{Destination: Destination{Name: name, Type: "local", Params: map[string]string{"path": path}}}
}

func setup(t *testing.T, a *App, src string, r Redundancy, dests ...DestinationInput) *SetupResult {
	t.Helper()
	res, err := a.Setup(context.Background(), SetupRequest{
		Destinations: dests, Redundancy: r, Passphrase: passphrase, Sources: []string{src},
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// finished waits for a started job and requires the given state.
func finished(t *testing.T, a *App, state string) func(*Job, error) *Job {
	return func(j *Job, err error) *Job {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		j, err = a.Wait(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != state {
			t.Fatalf("%s job %s: %s %s", j.Kind, j.State, j.Error, j.Summary)
		}
		return j
	}
}

// configure writes a configuration without creating a backup.
func configure(t *testing.T, a *App, edit func(*Config)) {
	t.Helper()
	c := defaultConfig()
	c.RepoID, c.SecretRef = "repo", "repo.1"
	c.Destinations = []Destination{{Name: "disk", Type: "local", Params: map[string]string{"path": filepath.Join(t.TempDir(), "gone", "x")}}}
	c.Redundancy = Redundancy{Data: 1}
	c.Sources = []string{t.TempDir()}
	if edit != nil {
		edit(&c)
	}
	if err := a.saveConfig(c); err != nil {
		t.Fatal(err)
	}
	if err := a.reload(); err != nil {
		t.Fatal(err)
	}
	if err := a.secrets.Set(secretUser(c.SecretRef, deviceName, deviceSecret), "nothing"); err != nil {
		t.Fatal(err)
	}
}
