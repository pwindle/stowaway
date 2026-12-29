package sftpstore

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

const password = "correct-horse-test"

type server struct {
	t      *testing.T
	dir    string
	ln     net.Listener
	signer ssh.Signer
	cfg    *ssh.ServerConfig

	logins  atomic.Int64
	budget  atomic.Int64 // bytes until the connection is cut; 0 = never
	stalled atomic.Bool  // stop reading, as a dead link would
	mute    atomic.Bool  // do not answer keepalives, but keep serving
	memory  atomic.Bool  // serve from memory, which has symbolic links everywhere
	quit    chan struct{}

	mu    sync.Mutex
	conns []net.Conn
}

type faultConn struct {
	net.Conn
	s *server
}

func (f faultConn) Read(p []byte) (int, error) {
	n, err := f.Conn.Read(p)
	if f.s.stalled.Load() {
		<-f.s.quit
		return 0, io.EOF
	}
	if f.s.budget.Load() > 0 && f.s.budget.Add(-int64(n)) <= 0 {
		f.s.budget.Store(0)
		f.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newServer(t *testing.T, extraKeys ...ssh.Signer) *server {
	t.Helper()
	s := &server{t: t, dir: t.TempDir(), signer: newSigner(t), quit: make(chan struct{})}
	s.cfg = &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if string(pw) != password {
				return nil, errors.New("no")
			}
			return nil, nil
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	s.cfg.AddHostKey(s.signer)
	for _, k := range extraKeys {
		s.cfg.AddHostKey(k)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			go s.serve(faultConn{c, s})
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		close(s.quit)
		s.dropAll()
	})
	return s
}

func (s *server) dropAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.Close()
	}
	s.conns = nil
}

func (s *server) serve(c net.Conn) {
	defer c.Close()
	sc, chans, reqs, err := ssh.NewServerConn(c, s.cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	s.logins.Add(1)
	go func() {
		for r := range reqs {
			if r.WantReply && !s.mute.Load() {
				r.Reply(false, nil)
			}
		}
	}()
	for nc := range chans {
		ch, requests, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range requests {
				ok := r.Type == "subsystem" && bytes.HasSuffix(r.Payload, []byte("sftp"))
				r.Reply(ok, nil)
				if !ok {
					continue
				}
				if s.memory.Load() {
					go func() {
						sftp.NewRequestServer(ch, sftp.InMemHandler()).Serve()
						ch.Close()
					}()
					continue
				}
				go func() {
					srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.dir))
					if err == nil {
						srv.Serve()
						srv.Close()
					}
					ch.Close()
				}()
			}
		}()
	}
}

func (s *server) config(extra map[string]string) storage.Config {
	host, port, _ := net.SplitHostPort(s.ln.Addr().String())
	cfg := storage.Config{
		Type: "sftp",
		Params: map[string]string{"host": host, "port": port, "user": "u", "path": "repo/sub",
			"host_key": ssh.FingerprintSHA256(s.signer.PublicKey())},
		Secrets: map[string]string{"password": password},
	}
	for k, v := range extra {
		cfg.Params[k] = v
	}
	return cfg
}

func (s *server) open(extra map[string]string) (storage.Backend, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := storage.Open(ctx, s.config(extra))
	if err == nil {
		s.t.Cleanup(func() { b.Close() })
	}
	return b, err
}

func (s *server) mustOpen(extra map[string]string) storage.Backend {
	s.t.Helper()
	b, err := s.open(extra)
	if err != nil {
		s.t.Fatal(err)
	}
	return b
}

func count(t *testing.T, b storage.Backend) int {
	t.Helper()
	n := 0
	if err := b.List(context.Background(), "", func(storage.Info) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestConformance(t *testing.T) {
	storagetest.Run(t, newServer(t).mustOpen(nil))
}

func TestConformanceOneConnectionWithoutPosixRename(t *testing.T) {
	if err := sftp.SetSFTPExtensions("statvfs@openssh.com"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sftp.SetSFTPExtensions("hardlink@openssh.com", "posix-rename@openssh.com", "statvfs@openssh.com")
	})
	storagetest.Run(t, newServer(t).mustOpen(map[string]string{"connections": "1"}))
}

func TestUnknownHostKey(t *testing.T) {
	s := newServer(t)
	empty := filepath.Join(t.TempDir(), "known_hosts")
	os.WriteFile(empty, nil, 0o600)
	_, err := s.open(map[string]string{"host_key": "", "known_hosts": empty})
	var unknown *UnknownHostKeyError
	if !errors.As(err, &unknown) || !errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("got %v", err)
	}
	if unknown.Fingerprint != ssh.FingerprintSHA256(s.signer.PublicKey()) || unknown.Host != s.ln.Addr().String() {
		t.Fatalf("got %+v", unknown)
	}
	if s.logins.Load() != 0 {
		t.Fatal("logged in to an unverified server")
	}
	s.mustOpen(map[string]string{"host_key": unknown.Fingerprint})
}

func TestChangedHostKey(t *testing.T) {
	s := newServer(t)
	other := newSigner(t).PublicKey()
	kh := filepath.Join(t.TempDir(), "known_hosts")
	os.WriteFile(kh, []byte(knownhosts.Line([]string{s.ln.Addr().String()}, other)+"\n"), 0o600)
	for _, extra := range []map[string]string{
		{"host_key": ssh.FingerprintSHA256(other)},
		{"host_key": string(ssh.MarshalAuthorizedKey(other))},
		{"host_key": "", "known_hosts": kh},
	} {
		_, err := s.open(extra)
		var mismatch *HostKeyMismatchError
		if !errors.As(err, &mismatch) || !errors.Is(err, storage.ErrPermanent) {
			t.Errorf("%v: got %v", extra, err)
		}
	}
	if s.logins.Load() != 0 {
		t.Fatal("logged in to an unverified server")
	}
}

func TestTrustedKeyForms(t *testing.T) {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, _ := ssh.NewSignerFromKey(rk)
	s := newServer(t, rsaSigner)
	kh := filepath.Join(t.TempDir(), "known_hosts")
	// Only the less preferred RSA key is known.
	os.WriteFile(kh, []byte(knownhosts.Line([]string{s.ln.Addr().String()}, rsaSigner.PublicKey())+"\n"), 0o600)
	s.mustOpen(map[string]string{"host_key": "", "known_hosts": kh})
	s.mustOpen(map[string]string{"host_key": ssh.FingerprintSHA256(rsaSigner.PublicKey())})
	s.mustOpen(map[string]string{"host_key": string(ssh.MarshalAuthorizedKey(rsaSigner.PublicKey()))})
}

func TestAuth(t *testing.T) {
	s := newServer(t)

	cfg := s.config(nil)
	cfg.Secrets["password"] = "wrong-secret-value"
	_, err := storage.Open(context.Background(), cfg)
	if !errors.Is(err, storage.ErrPermanent) || strings.Contains(err.Error(), "wrong-secret-value") {
		t.Fatalf("wrong password: %v", err)
	}

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("pp"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Secrets = map[string]string{"private_key": string(pem.EncodeToMemory(block)), "private_key_passphrase": "pp"}
	b, err := storage.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
}

func TestDroppedMidTransfer(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	b := s.mustOpen(map[string]string{"connections": "1"})
	data := make([]byte, 4<<20)
	rand.Read(data)

	// Without retries: the Put fails, retryably, and leaves nothing visible.
	s.budget.Store(1 << 20)
	err := b.Put(ctx, "data/aa/big", data)
	if err == nil || errors.Is(err, storage.ErrPermanent) || errors.Is(err, storage.ErrNotExist) {
		t.Fatalf("interrupted put: %v", err)
	}
	if n := count(t, b); n != 0 {
		t.Fatalf("%d objects visible after interrupted put", n)
	}

	r := storage.WithRetry(b, storage.RetryOptions{Base: time.Millisecond})
	s.budget.Store(1 << 20)
	if err := r.Put(ctx, "data/aa/big", data); err != nil {
		t.Fatal(err)
	}
	s.budget.Store(1) // cut on the next request
	got, err := r.Get(ctx, "data/aa/big", 0, -1)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("get after drop: %d bytes, %v", len(got), err)
	}
	s.dropAll() // an idle connection dies
	if _, err := r.Stat(ctx, "data/aa/big"); err != nil {
		t.Fatal(err)
	}
}

func TestCancelStuckTransfer(t *testing.T) {
	s := newServer(t)
	b := s.mustOpen(nil)
	s.stalled.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := b.Put(ctx, "data/stuck", make([]byte, 8<<20))
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
}

func TestKeepaliveDetectsDeadLink(t *testing.T) {
	every, timeout := keepaliveEvery, keepaliveTimeout
	keepaliveEvery, keepaliveTimeout = 50*time.Millisecond, 500*time.Millisecond
	defer func() { keepaliveEvery, keepaliveTimeout = every, timeout }()
	s := newServer(t)
	b := s.mustOpen(nil)
	s.stalled.Store(true)
	done := make(chan error, 1)
	go func() { _, err := b.Stat(context.Background(), "data/x"); done <- err }()
	select {
	case err := <-done:
		if err == nil || errors.Is(err, storage.ErrNotExist) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("hung on a dead link")
	}
}

func TestLeftoverTempAndListReentry(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	b := s.mustOpen(map[string]string{"connections": "1"})
	if err := b.Put(ctx, "data/ab/x", []byte("x")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.dir, "repo", "sub", "data", "ab")
	stale := filepath.Join(dir, tmpPrefix+"stale")
	os.WriteFile(filepath.Join(dir, tmpPrefix+"fresh"), []byte("part"), 0o600)
	os.WriteFile(stale, []byte("part"), 0o600)
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(stale, old, old)
	n := 0
	err := b.List(ctx, "data/", func(i storage.Info) error {
		n++
		_, err := b.Get(ctx, i.Key, 0, -1) // must not deadlock
		return err
	})
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale temp file not removed")
	}
	// The root disappearing is not an empty listing.
	os.RemoveAll(filepath.Join(s.dir, "repo"))
	for _, prefix := range []string{"", "data/"} {
		if err := b.List(ctx, prefix, func(storage.Info) error { return nil }); err == nil {
			t.Errorf("List(%q) succeeded without a root", prefix)
		}
	}
}

func TestExpectExisting(t *testing.T) {
	s := newServer(t)
	look := map[string]string{"expect_existing": "true"}
	if _, err := s.open(look); err == nil {
		t.Fatal("opened a folder that does not exist")
	}
	if _, err := os.Stat(filepath.Join(s.dir, "repo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the folder was created", err)
	}
	s.mustOpen(nil)
	s.mustOpen(look)
}
