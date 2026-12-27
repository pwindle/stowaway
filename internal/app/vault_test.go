package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"stowaway/internal/storage"
	_ "stowaway/internal/storage/webdavstore"
)

// The storage type "vault" is a server where the credentials decide which
// storage one sees, as on WebDAV and SFTP.
var vaults struct {
	sync.Mutex
	m map[string]storage.Backend // by user + ":" + password
	// fail may make a Put fail. It is told the password in use.
	fail func(key, password string) error
}

type vaultStore struct {
	storage.Backend
	password string
}

func (v vaultStore) Close() error { return nil }

func (v vaultStore) Put(ctx context.Context, key string, data []byte) error {
	vaults.Lock()
	fail := vaults.fail
	vaults.Unlock()
	if fail != nil {
		if err := fail(key, v.password); err != nil {
			return err
		}
	}
	return v.Backend.Put(ctx, key, data)
}

func init() {
	storage.Register(storage.Type{
		Name:   "vault",
		Fields: []storage.Field{{Key: "user", Secret: true}, {Key: "password", Secret: true}},
		Open: func(_ context.Context, c storage.Config) (storage.Backend, error) {
			vaults.Lock()
			defer vaults.Unlock()
			b, ok := vaults.m[c.Secrets["user"]+":"+c.Secrets["password"]]
			if !ok {
				return nil, storage.Permanent(errors.New("login failed"))
			}
			return vaultStore{b, c.Secrets["password"]}, nil
		},
	})
}

func setVaults(t *testing.T, m map[string]storage.Backend, fail func(key, password string) error) {
	set := func(m map[string]storage.Backend, fail func(key, password string) error) {
		vaults.Lock()
		defer vaults.Unlock()
		vaults.m, vaults.fail = m, fail
	}
	set(m, fail)
	t.Cleanup(func() { set(nil, nil) })
}

func vault(name, user, password string) DestinationInput {
	return DestinationInput{Destination: Destination{Name: name, Type: "vault"}, Secrets: map[string]string{"user": user, "password": password}}
}

// A keychain that fails half way must not leave the new password with the old
// user name: neither would work.
func TestUpdateSecretsIsAllOrNothing(t *testing.T) {
	src, _ := sources(t)
	b := storage.NewMem()
	setVaults(t, map[string]storage.Backend{"alice:pw01": b, "carol:pw02": b}, nil)
	a := newApp(t, t.TempDir())
	ring := &fakeRing{}
	a.secrets.ring = ring
	setup(t, a, src, Redundancy{}, vault("v", "alice", "pw01"))

	failing := true
	ring.failSet = func(user string) error {
		if failing && strings.HasSuffix(user, "/user") {
			failing = false
			return errors.New("the keychain is locked")
		}
		return nil
	}
	next := map[string]string{"user": "carol", "password": "pw02"}
	if err := a.UpdateSecrets(context.Background(), "v", next); err == nil {
		t.Fatal("the failure was not reported")
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
	if err := a.UpdateSecrets(context.Background(), "v", next); err != nil {
		t.Fatal(err)
	}
	finished(t, a, JobDone)(a.StartBackup("user", false))
}

func TestUpdateSecretsRefusesAnotherBackup(t *testing.T) {
	src, _ := sources(t)
	ctx := context.Background()
	bobs := map[string]string{"user": "bob", "password": "pw02"}
	for _, n := range []int{1, 2} {
		setVaults(t, map[string]storage.Backend{
			"alice:pw01": storage.NewMem(), "bob:pw02": storage.NewMem(), "eve:pw03": storage.NewMem(), "dan:pw04": storage.NewMem(),
		}, nil)
		r := Redundancy{Data: 1, Parity: n - 1}
		other, a := newApp(t, t.TempDir()), newApp(t, t.TempDir())
		setup(t, other, src, r, []DestinationInput{vault("v", "bob", "pw02"), vault("w", "dan", "pw04")}[:n]...)
		setup(t, a, src, r, []DestinationInput{vault("v", "alice", "pw01"), vault("w", "eve", "pw03")}[:n]...)
		if err := a.UpdateSecrets(ctx, "v", bobs); err == nil {
			t.Errorf("%d destinations: accepted credentials for somebody else's backup", n)
		}
		finished(t, a, JobDone)(a.StartBackup("user", false))

		// The same storage under other credentials is fine.
		vaults.Lock()
		vaults.m["alice:new1"] = vaults.m["alice:pw01"]
		delete(vaults.m, "alice:pw01")
		vaults.Unlock()
		if err := a.UpdateSecrets(ctx, "v", map[string]string{"password": "new1"}); err != nil {
			t.Errorf("%d destinations: %v", n, err)
		}
		finished(t, a, JobDone)(a.StartBackup("user", false))
	}
}

// Servers and plugins may repeat what they were sent. That must not reach the
// job history, the state, the status page or the event stream.
func TestStorageErrorsKeepSecrets(t *testing.T) {
	src, _ := sources(t)
	const secret = "hunter2hunter2"
	for n, dests := range map[int][]DestinationInput{
		1: {vault("v", "dav", secret)},
		2: {vault("v", "dav", secret), vault("w", "dav", "other-secret")},
	} {
		setVaults(t, map[string]storage.Backend{"dav:" + secret: storage.NewMem(), "dav:other-secret": storage.NewMem()}, nil)
		a := newApp(t, t.TempDir())
		setup(t, a, src, Redundancy{Data: 1, Parity: n - 1}, dests...)
		vaults.Lock()
		vaults.fail = func(key, password string) error {
			if password == secret && strings.HasPrefix(key, "data/") {
				return storage.Permanent(fmt.Errorf("401: no such login %s", password))
			}
			return nil
		}
		vaults.Unlock()
		events, stop := a.Subscribe()
		j, err := a.StartBackup("user", false)
		if err != nil {
			t.Fatal(err)
		}
		if j, err = a.Wait(context.Background(), j.ID); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(j.Error, "401") {
			t.Fatalf("%d destinations: the backup did not fail as planned: %s %s", n, j.State, j.Error)
		}
		s, err := a.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		stop()
		seen := map[string]string{"job": fmt.Sprintf("%+v", *j), "status": fmt.Sprintf("%+v", *s)}
		for e := range events {
			seen["event "+e.Type] += fmt.Sprintf("%+v\n", e.Data)
		}
		for _, f := range []string{jobsFile, stateFile, configFile} {
			b, err := os.ReadFile(filepath.Join(a.Home(), f))
			if err != nil {
				t.Fatal(err)
			}
			seen[f] = string(b)
		}
		for where, text := range seen {
			if strings.Contains(text, secret) {
				t.Errorf("%d destinations: the password is in %s", n, where)
			}
		}
	}
}

// A password pasted as part of an address is still a password.
func TestPasswordInAddressIsASecret(t *testing.T) {
	d, err := normalize(DestinationInput{Destination: Destination{Name: "x", Type: "webdav",
		Params: map[string]string{"url": "https://bob:hunter22@dav.example/a%20b/"}}})
	if err != nil {
		t.Fatal(err)
	}
	if d.Params["url"] != "https://dav.example/a%20b/" || d.Params["user"] != "bob" || d.Secrets["password"] != "hunter22" ||
		len(d.SecretKeys) != 1 || d.SecretKeys[0] != "password" {
		t.Errorf("%+v", d)
	}
	d, err = normalize(DestinationInput{Destination: Destination{Name: "x", Type: "webdav",
		Params: map[string]string{"url": "https://bob@dav.example/"}}})
	if err != nil || d.Params["url"] != "https://bob@dav.example/" {
		t.Errorf("%+v %v", d, err)
	}
}
