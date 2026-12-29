// Package sftpstore stores objects on an SFTP server.
package sftpstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"stowaway/internal/storage"
)

const (
	// tmpPrefix starts temporary file names. '~' is not allowed in keys.
	tmpPrefix = "~tmp-"
	staleAge  = 24 * time.Hour
)

func init() {
	storage.Register(storage.Type{
		Name:  "sftp",
		Title: "SFTP server or Hetzner Storage Box",
		Help:  "Stores backups on any server you can reach over SSH. Log in with a password or a private key.",
		Fields: []storage.Field{
			{Key: "host", Label: "Server", Required: true},
			{Key: "port", Label: "Port", Default: "22", Help: "Hetzner Storage Boxes also offer port 23."},
			{Key: "user", Label: "User name", Required: true},
			{Key: "path", Label: "Folder", Help: "Relative paths start in the login folder.", Required: true},
			{Key: "password", Label: "Password", Secret: true},
			{Key: "private_key", Label: "Private key", Help: "The contents of the key file (PEM).", Secret: true},
			{Key: "private_key_passphrase", Label: "Key passphrase", Secret: true},
			{Key: "host_key", Label: "Server key fingerprint", Help: "SHA256:... or a public key line. Needed unless the server is in known_hosts."},
			{Key: "known_hosts", Label: "known_hosts file", Help: "Default: ~/.ssh/known_hosts."},
		},
		Open: open,
	})
}

type store struct {
	addr, user, root string
	auth             []ssh.AuthMethod
	verify           *verifier

	slots chan struct{} // one token per operation that may run at once
	dirs  sync.Map      // directories known to exist
	// sawConfig is set once the object "config" is known to be stored. While
	// it is, a folder without it is an outage, not an empty destination.
	sawConfig atomic.Bool

	mu     sync.Mutex
	idle   []*conn // used last in, first out, so warm connections are reused
	live   map[*conn]bool
	closed bool
}

func open(ctx context.Context, cfg storage.Config) (storage.Backend, error) {
	bad := func(format string, args ...any) (storage.Backend, error) {
		return nil, storage.Permanent(fmt.Errorf("sftp: "+format, args...))
	}
	host, user, root := strings.TrimSpace(cfg.Get("host")), cfg.Get("user"), cfg.Get("path")
	if host == "" || user == "" || root == "" {
		return bad("host, user and path are required")
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	port := cfg.Get("port")
	if port == "" {
		port = "22"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return bad("invalid port %q", port)
	}
	connections := 4
	if v := cfg.Get("connections"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 32 {
			return bad("connections must be between 1 and 32")
		}
		connections = n
	}
	// SFTP starts in the login folder, so "~/x" is simply "x".
	if root == "~" {
		root = "."
	}
	root = path.Clean(strings.TrimPrefix(root, "~/"))

	s := &store{
		addr:  net.JoinHostPort(host, port),
		user:  user,
		root:  root,
		slots: make(chan struct{}, connections),
		live:  map[*conn]bool{},
	}

	if pem := cfg.Get("private_key"); pem != "" {
		var signer ssh.Signer
		var err error
		if pass := cfg.Get("private_key_passphrase"); pass != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(pem), []byte(pass))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(pem))
		}
		if err != nil {
			var missing *ssh.PassphraseMissingError
			if errors.As(err, &missing) {
				return bad("the private key is encrypted: set private_key_passphrase")
			}
			return bad("cannot read the private key (wrong passphrase or not a PEM key)")
		}
		s.auth = append(s.auth, ssh.PublicKeys(signer))
	}
	if pw := cfg.Get("password"); pw != "" {
		s.auth = append(s.auth, ssh.Password(pw), ssh.KeyboardInteractive(
			func(_, _ string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range answers {
					if !echos[i] {
						answers[i] = pw
					}
				}
				return answers, nil
			}))
	}
	if len(s.auth) == 0 {
		return bad("set a password or a private_key")
	}

	verify, err := newVerifier(s.addr, cfg.Get("host_key"), cfg.Get("known_hosts"))
	if err != nil {
		return nil, storage.Permanent(err)
	}
	s.verify = verify
	expect, _ := strconv.ParseBool(cfg.Get("expect_existing"))
	// Fail fast: connect once and make sure the folder is usable.
	err = s.with(ctx, func(c *conn) error {
		fi, err := c.sftp.Stat(s.root)
		if errors.Is(err, os.ErrNotExist) {
			if expect {
				return storage.Permanent(fmt.Errorf("sftp: there is no folder %s", s.root))
			}
			if err := c.sftp.MkdirAll(s.root); err != nil {
				return classify("create folder", s.root, err)
			}
			return nil
		}
		if err != nil {
			return classify("open folder", s.root, err)
		}
		if !fi.IsDir() {
			return storage.Permanent(fmt.Errorf("sftp: %s is not a folder", s.root))
		}
		return nil
	})
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// with runs fn on a pooled connection, dialling if needed. Cancelling ctx cuts
// the connection, so a stuck transfer returns at once.
func (s *store) with(ctx context.Context, fn func(*conn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.slots }()

	c, err := s.acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	stop := context.AfterFunc(ctx, c.abort)
	err = fn(c)
	aborted := !stop()
	s.release(c, !aborted && (err == nil || answered(err)))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// acquire returns an idle connection, or dials one.
func (s *store) acquire(ctx context.Context) (*conn, error) {
	closed := storage.Permanent(errors.New("sftp: backend is closed"))
	s.mu.Lock()
	for {
		if s.closed {
			s.mu.Unlock()
			return nil, closed
		}
		if len(s.idle) == 0 {
			break
		}
		c := s.idle[len(s.idle)-1]
		s.idle = s.idle[:len(s.idle)-1]
		if !c.isDead() {
			s.mu.Unlock()
			return c, nil
		}
		delete(s.live, c)
		go c.close()
	}
	s.mu.Unlock()

	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		c.close()
		return nil, closed
	}
	s.live[c] = true
	return c, nil
}

// release returns a healthy connection to the pool and closes any other.
func (s *store) release(c *conn, healthy bool) {
	s.mu.Lock()
	if healthy && !s.closed {
		s.idle = append(s.idle, c)
		s.mu.Unlock()
		return
	}
	delete(s.live, c)
	s.mu.Unlock()
	c.close()
}

// answered reports whether err came with a reply from a working connection.
// After any other error the connection is replaced.
func answered(err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, storage.ErrNotExist) || errors.Is(err, storage.ErrPermanent) {
		return true
	}
	var status *sftp.StatusError
	// 6 and 7 are "no connection" and "connection lost".
	return errors.As(err, &status) && status.Code != 6 && status.Code != 7
}

// classify describes err and marks it if retrying cannot help.
func classify(op, name string, err error) error {
	wrapped := fmt.Errorf("sftp: %s %s: %w", op, name, err)
	var status *sftp.StatusError
	// 12 write protected, 14 no space, 15 quota exceeded.
	if errors.Is(err, os.ErrPermission) ||
		(errors.As(err, &status) && (status.Code == 12 || status.Code == 14 || status.Code == 15)) {
		return storage.Permanent(wrapped)
	}
	return wrapped
}

func (s *store) file(key string) (string, error) {
	if !storage.ValidKey(key) {
		return "", storage.Permanent(fmt.Errorf("sftp: invalid key %q", key))
	}
	return path.Join(s.root, key), nil
}

func (s *store) saw(key string) {
	if key == "config" {
		s.sawConfig.Store(true)
	}
}

// dangling reports a symbolic link between p and the root that leads nowhere:
// what lies behind it is unreachable, not gone.
func (s *store) dangling(c *conn, p string) error {
	for ; p != s.root && p != "." && p != "/"; p = path.Dir(p) {
		li, err := c.sftp.Lstat(p)
		if err != nil || li.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		if _, err := c.sftp.Stat(p); err != nil {
			return fmt.Errorf("sftp: %s is a link that cannot be followed (drive not mounted?): %v", p, err)
		}
	}
	return nil
}

// absent is asked when something seems not to exist at p. It returns an error
// if that cannot be believed, because the destination itself is not there. The
// error must not read as storage.ErrNotExist.
func (s *store) absent(c *conn, p string) error {
	fi, err := c.sftp.Stat(s.root)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("sftp: the folder %s is gone (drive not mounted?): %v", s.root, err)
	}
	if s.sawConfig.Load() {
		if _, err := c.sftp.Stat(path.Join(s.root, "config")); err != nil {
			return fmt.Errorf("sftp: %s no longer holds its config (drive not mounted?): %v", s.root, err)
		}
	}
	return s.dangling(c, p)
}

func (s *store) mkdirs(c *conn, dir string) error {
	if dir == s.root || dir == "." || dir == "/" {
		return nil
	}
	if _, ok := s.dirs.Load(dir); ok {
		return nil
	}
	if err := s.mkdirs(c, path.Dir(dir)); err != nil {
		return err
	}
	if err := c.sftp.Mkdir(dir); err != nil {
		// It usually exists already, perhaps created by a concurrent Put.
		if fi, serr := c.sftp.Stat(dir); serr != nil || !fi.IsDir() {
			return err
		}
	}
	s.dirs.Store(dir, true)
	return nil
}

func (s *store) Put(ctx context.Context, key string, data []byte) error {
	p, err := s.file(key)
	if err != nil {
		return err
	}
	return s.with(ctx, func(c *conn) error {
		if err := s.put(c, p, data); err != nil {
			return classify("put", key, err)
		}
		s.saw(key)
		return nil
	})
}

func (s *store) put(c *conn, p string, data []byte) (err error) {
	dir := path.Dir(p)
	var rnd [12]byte
	rand.Read(rnd[:])
	tmp := path.Join(dir, tmpPrefix+hex.EncodeToString(rnd[:]))

	var f *sftp.File
	for attempt := 0; ; attempt++ {
		if err := s.mkdirs(c, dir); err != nil {
			return err
		}
		f, err = c.sftp.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err == nil {
			break
		}
		if attempt > 0 || !errors.Is(err, os.ErrNotExist) {
			return err
		}
		s.dirs.Clear() // a folder was removed behind our back
	}
	closed := false
	defer func() {
		if err != nil {
			if !closed {
				f.Close()
			}
			c.sftp.Remove(tmp)
		}
	}()
	if _, err := f.ReadFromWithConcurrency(bytes.NewReader(data), 64); err != nil {
		return err
	}
	if _, ok := c.sftp.HasExtension("fsync@openssh.com"); ok {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	closed = true
	if err := f.Close(); err != nil {
		return err
	}
	fi, err := c.sftp.Stat(tmp)
	if err != nil {
		return err
	}
	if fi.Size() != int64(len(data)) {
		return fmt.Errorf("server stored %d of %d bytes", fi.Size(), len(data))
	}
	if _, ok := c.sftp.HasExtension("posix-rename@openssh.com"); ok {
		return c.sftp.PosixRename(tmp, p)
	}
	// Plain rename refuses to replace a file.
	first := c.sftp.Rename(tmp, p)
	if first == nil {
		return nil
	}
	if err := c.sftp.Remove(p); err != nil {
		return first
	}
	return c.sftp.Rename(tmp, p)
}

func (s *store) Get(ctx context.Context, key string, offset, length int64) (out []byte, err error) {
	p, err := s.file(key)
	if err != nil {
		return nil, err
	}
	err = s.with(ctx, func(c *conn) error {
		f, err := c.sftp.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			if err := s.absent(c, p); err != nil {
				return err
			}
			return fmt.Errorf("sftp: %s: %w", key, storage.ErrNotExist)
		}
		if err != nil {
			return classify("get", key, err)
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return classify("get", key, err)
		}
		if fi.IsDir() {
			return fmt.Errorf("sftp: %s: %w", key, storage.ErrNotExist)
		}
		n, err := storage.CheckRange(key, fi.Size(), offset, length)
		if err != nil {
			return err
		}
		buf := make([]byte, n)
		if n > 0 {
			m, err := f.ReadAt(buf, offset)
			if int64(m) != n {
				if err == nil || errors.Is(err, io.EOF) {
					err = io.ErrUnexpectedEOF
				}
				return classify("get", key, err)
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return classify("get", key, err)
			}
		}
		out = buf
		s.saw(key)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *store) Stat(ctx context.Context, key string) (out storage.Info, err error) {
	p, err := s.file(key)
	if err != nil {
		return out, err
	}
	err = s.with(ctx, func(c *conn) error {
		fi, err := c.sftp.Stat(p)
		if errors.Is(err, os.ErrNotExist) || (err == nil && fi.IsDir()) {
			if err := s.absent(c, p); err != nil {
				return err
			}
			return fmt.Errorf("sftp: %s: %w", key, storage.ErrNotExist)
		}
		if err != nil {
			return classify("stat", key, err)
		}
		s.saw(key)
		out = storage.Info{Key: key, Size: fi.Size(), ModTime: fi.ModTime()}
		return nil
	})
	return out, err
}

// List gathers the whole listing before calling fn, so that fn may use the
// backend without waiting for the connection that is listing.
func (s *store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	start := ""
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		start = prefix[:i]
		if !storage.ValidKey(start) {
			return ctx.Err()
		}
	}
	var infos []storage.Info
	err := s.with(ctx, func(c *conn) error {
		var walk func(rel string) error
		walk = func(rel string) error {
			dir := path.Join(s.root, rel)
			entries, err := c.sftp.ReadDirContext(ctx, dir)
			if err != nil {
				// A prefix naming nothing is fine, but only while the root
				// is still there.
				if rel == start && rel != "" && answered(err) {
					if _, rerr := c.sftp.Stat(s.root); rerr == nil {
						fi, serr := c.sftp.Stat(dir)
						if errors.Is(serr, os.ErrNotExist) || (serr == nil && !fi.IsDir()) {
							return s.dangling(c, dir)
						}
					}
				}
				return classify("list", dir, err)
			}
			for _, e := range entries {
				name := e.Name()
				key := path.Join(rel, name)
				full := path.Join(dir, name)
				if strings.HasPrefix(name, tmpPrefix) {
					if !e.IsDir() && time.Since(e.ModTime()) > staleAge {
						c.sftp.Remove(full) // best effort
					}
					continue
				}
				if !storage.ValidKey(name) || !storage.ValidKey(key) {
					continue
				}
				if e.Mode()&fs.ModeSymlink != 0 {
					e, err = c.sftp.Stat(full)
					if errors.Is(err, os.ErrNotExist) {
						if d := key + "/"; !strings.HasPrefix(key, prefix) && !strings.HasPrefix(prefix, d) {
							continue
						}
						if err := s.dangling(c, full); err != nil {
							return err
						}
						continue
					}
					if err != nil {
						return classify("list", full, err)
					}
				}
				if e.IsDir() {
					if d := key + "/"; strings.HasPrefix(d, prefix) || strings.HasPrefix(prefix, d) {
						if err := walk(key); err != nil {
							return err
						}
					}
				} else if strings.HasPrefix(key, prefix) {
					infos = append(infos, storage.Info{Key: key, Size: e.Size(), ModTime: e.ModTime()})
				}
			}
			return nil
		}
		if err := walk(start); err != nil {
			return err
		}
		if len(infos) == 0 {
			return s.absent(c, path.Join(s.root, start))
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, i := range infos {
		s.saw(i.Key)
		if err := fn(i); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) Delete(ctx context.Context, key string) error {
	p, err := s.file(key)
	if err != nil {
		return err
	}
	if key == "config" {
		s.sawConfig.Store(false)
	}
	return s.with(ctx, func(c *conn) error {
		fi, err := c.sftp.Lstat(p)
		if errors.Is(err, os.ErrNotExist) || (err == nil && fi.IsDir()) {
			return s.absent(c, p)
		}
		if err == nil {
			err = c.sftp.Remove(p)
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return classify("delete", key, err)
	})
}

func (s *store) Location() string {
	return "sftp://" + s.user + "@" + s.addr + "/" + strings.TrimPrefix(s.root, "/")
}

func (s *store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for c := range s.live {
		c.abort()
	}
	return nil
}
