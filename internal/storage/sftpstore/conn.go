package sftpstore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"stowaway/internal/storage"
)

// Variables so that tests can shorten them.
var (
	dialTimeout      = 30 * time.Second
	keepaliveEvery   = 15 * time.Second
	keepaliveTimeout = 30 * time.Second
)

type conn struct {
	net  net.Conn
	live *liveness
	ssh  *ssh.Client
	sftp *sftp.Client
	dead chan struct{} // closed when the SSH connection ends
}

// liveness notes when the server was last heard from.
type liveness struct {
	net.Conn
	heard atomic.Int64 // unix nanoseconds
}

func (l *liveness) Read(p []byte) (int, error) {
	n, err := l.Conn.Read(p)
	if n > 0 {
		l.heard.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *conn) isDead() bool {
	select {
	case <-c.dead:
		return true
	default:
		return false
	}
}

// abort cuts the TCP connection, which unblocks everything using it.
func (c *conn) abort() { c.net.Close() }

func (c *conn) close() {
	c.abort()
	c.sftp.Close()
	c.ssh.Close()
}

// keepalive aborts the connection if the server stops answering, so that a
// dead link cannot hang a transfer forever.
func (c *conn) keepalive(every, timeout time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-c.dead:
			return
		case <-tick.C:
		}
		reply := make(chan error, 1)
		go func() {
			_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		if c.await(reply, timeout) {
			continue
		}
		c.abort()
		return
	}
}

// await waits for the answer to a keepalive. The answer queues behind whatever
// is being transferred, so on a slow line it can be very late: the link is only
// dead if nothing at all arrives from the server for timeout.
func (c *conn) await(reply <-chan error, timeout time.Duration) bool {
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		select {
		case err := <-reply:
			return err == nil
		case <-c.dead:
			return true
		case <-t.C:
			quiet := time.Since(time.Unix(0, c.live.heard.Load()))
			if quiet >= timeout {
				return false
			}
			t.Reset(timeout - quiet)
		}
	}
}

// dial opens one connection. A server may hold several host keys; if the
// trusted fingerprint is not the preferred one, the other families are tried.
func (s *store) dial(ctx context.Context) (*conn, error) {
	c, err := s.dialWith(ctx, nil)
	var mismatch *HostKeyMismatchError
	if s.verify.pinFP == "" || !errors.As(err, &mismatch) {
		return c, err
	}
	for _, algos := range keyFamilies {
		if other, err := s.dialWith(ctx, algos); err == nil {
			return other, nil
		}
	}
	return nil, err
}

func (s *store) dialWith(ctx context.Context, algos []string) (*conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	nc, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, fmt.Errorf("sftp: connect to %s: %w", s.addr, err)
	}
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()

	if algos == nil {
		algos = s.verify.algorithms(s.addr, nc.RemoteAddr())
	}
	var keyErr error
	cfg := &ssh.ClientConfig{
		User: s.user,
		Auth: s.auth,
		HostKeyCallback: func(_ string, remote net.Addr, key ssh.PublicKey) error {
			keyErr = s.verify.check(s.addr, remote, key)
			return keyErr
		},
		HostKeyAlgorithms: algos,
	}
	live := &liveness{Conn: nc}
	sc, chans, reqs, err := ssh.NewClientConn(live, s.addr, cfg)
	if err != nil {
		nc.Close()
		switch {
		case keyErr != nil:
			return nil, storage.Permanent(keyErr)
		case strings.Contains(err.Error(), "unable to authenticate"):
			return nil, storage.Permanent(fmt.Errorf("sftp: %s@%s: login refused (check the user name, password or key)", s.user, s.addr))
		}
		return nil, fmt.Errorf("sftp: connect to %s: %w", s.addr, err)
	}
	client := ssh.NewClient(sc, chans, reqs)
	sf, err := sftp.NewClient(client,
		sftp.UseConcurrentWrites(true),
		sftp.UseConcurrentReads(true),
		sftp.MaxConcurrentRequestsPerFile(64))
	if err != nil {
		nc.Close()
		client.Close()
		return nil, fmt.Errorf("sftp: start session on %s: %w", s.addr, err)
	}
	c := &conn{net: nc, live: live, ssh: client, sftp: sf, dead: make(chan struct{})}
	go func() {
		client.Wait()
		close(c.dead)
	}()
	go c.keepalive(keepaliveEvery, keepaliveTimeout)
	if !stop() {
		c.close()
		return nil, fmt.Errorf("sftp: connect to %s: %w", s.addr, ctx.Err())
	}
	return c, nil
}
