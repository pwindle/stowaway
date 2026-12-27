// Package server serves the web UI and the JSON API of docs/HTTP_API.md on the
// loopback interface.
//
// The API can read every backed-up file and start restores that write files, so
// the browser is treated as hostile. All protections are applied around the
// whole handler (see security.go): a route added to apiRoutes is protected
// without doing anything.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/crypto"
	"stowaway/internal/web"
)

// DefaultAddr is where the server listens unless told otherwise.
const DefaultAddr = "127.0.0.1:7878"

const (
	apiTokenFile = "api-token"
	infoFile     = "server.json"
)

// Options configures a Server.
type Options struct {
	// Addr is a loopback address. "" means DefaultAddr, or a random free port
	// if that one is taken.
	Addr string
	// Home receives api-token and server.json. "" means the service's home.
	Home string
	// UI holds the files of the web UI; nil: the embedded ones.
	UI fs.FS
	// Logf receives errors worth knowing about; nil: log.Printf.
	Logf func(format string, args ...any)
	// Quit ends the service; nil: that cannot be done from here.
	Quit func()
	// Updates finds and installs new versions; nil: there is nothing to do that.
	Updates Updater
}

// Updater finds and installs new versions of the program.
type Updater interface {
	Updates() UpdateStatus
	CheckUpdates(ctx context.Context) error
	InstallUpdate(reopen bool) error
}

// UpdateStatus says which versions there are.
type UpdateStatus struct {
	Version    string    `json:"version"`             // this one
	Source     bool      `json:"source"`              // this copy knows where to look
	CanInstall bool      `json:"can_install"`         // and can replace itself
	Checked    time.Time `json:"checked,omitzero"`    // last successful look
	Available  string    `json:"available,omitempty"` // a newer version
	Notes      string    `json:"notes,omitempty"`
	Date       time.Time `json:"date,omitzero"`
	Busy       string    `json:"busy,omitempty"` // "waiting" for a job to end, "downloading", "installing"
	// Waiting is why Available is not installed yet, if that happens by itself:
	// "page" is open, a "job" is running, or it is put off until "later".
	Waiting string `json:"waiting,omitempty"`
	Failed  string `json:"failed,omitempty"` // a version that did not work here
	Error   string `json:"error,omitempty"`
}

// Info is the content of <home>/server.json, by which the CLI finds a running
// server.
type Info struct {
	Host string `json:"host,omitempty"` // "" means 127.0.0.1
	Port int    `json:"port"`
	PID  int    `json:"pid"`
}

// Server is the local HTTP server.
type Server struct {
	svc     Service
	home    string
	ui      fs.FS
	logf    func(format string, args ...any)
	ln      net.Listener
	host    string // host name or address used in URLs
	port    int
	auth    *auth
	handler http.Handler
	served  atomic.Bool
	quit    func()
	updates Updater
	streams atomic.Int64 // open pages

	// Changed only by tests, before serving.
	heartbeat    time.Duration
	writeTimeout time.Duration
}

// New prepares the API token and starts listening, so that URL and LoginURL are
// valid at once. Requests are answered once ListenAndServe runs.
func New(svc Service, o Options) (*Server, error) {
	if svc == nil {
		return nil, errors.New("server: no service")
	}
	s := &Server{
		svc:          svc,
		home:         o.Home,
		ui:           o.UI,
		logf:         o.Logf,
		quit:         o.Quit,
		updates:      o.Updates,
		heartbeat:    15 * time.Second,
		writeTimeout: 5 * time.Minute,
	}
	if s.home == "" {
		s.home = svc.Home()
	}
	if s.home == "" {
		return nil, errors.New("server: no home directory")
	}
	if s.ui == nil {
		s.ui = web.FS()
	}
	if s.logf == nil {
		s.logf = log.Printf
	}

	addr, fallback := o.Addr, false
	if addr == "" {
		addr, fallback = DefaultAddr, true
	}
	host, port, err := loopbackAddr(addr)
	if err != nil {
		return nil, err
	}
	token, err := loadAPIToken(s.home)
	if err != nil {
		return nil, fmt.Errorf("server: API token: %w", err)
	}
	s.auth = newAuth(token)

	s.ln, err = net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil && fallback && addrTaken(err) {
		s.ln, err = net.Listen("tcp", net.JoinHostPort(host, "0"))
	}
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	s.host = host
	s.port = s.ln.Addr().(*net.TCPAddr).Port
	s.handler = s.secure(s.apiRoutes(), http.HandlerFunc(s.serveStatic))
	return s, nil
}

// addrTaken reports whether listening failed because of the port. Windows uses
// its own error numbers, and denies access to reserved ports.
func addrTaken(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	const wsaeacces, wsaeaddrinuse = 10013, 10048
	return errno == syscall.EADDRINUSE || errno == syscall.EACCES || errno == wsaeacces || errno == wsaeaddrinuse
}

// loopbackAddr splits addr and refuses anything that is not loopback.
func loopbackAddr(addr string) (host, port string, err error) {
	host, port, err = net.SplitHostPort(addr)
	if err != nil {
		return "", "", fmt.Errorf("server: bad address %q: %w", addr, err)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", "", fmt.Errorf("server: bad port in %q", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return "127.0.0.1", port, nil // do not trust the resolver
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return "", "", fmt.Errorf("server: refusing to listen on %q: only loopback addresses are allowed", addr)
	}
	return host, port, nil
}

// URL is the address of the UI, without a login.
func (s *Server) URL() string {
	return "http://" + net.JoinHostPort(s.host, strconv.Itoa(s.port))
}

// LoginURL returns a URL that signs a browser in, once, within two minutes.
func (s *Server) LoginURL() string { return s.loginURL(loginTTL) }

func (s *Server) loginURL(ttl time.Duration) string {
	return s.URL() + "/?token=" + s.auth.newLoginToken(ttl)
}

// Open reports whether a browser has the page open right now.
func (s *Server) Open() bool { return s.streams.Load() > 0 }

// Watched reports whether somebody seems to be using the page. It outlasts the
// connection of the page a little, as that breaks when a computer sleeps.
func (s *Server) Watched() bool {
	return s.Open() || s.auth.usedWithin(2*time.Minute)
}

// linkTTL is how long a login link lasts. On Linux other users can read the
// command line of the browser it is passed to, so such a link expires sooner.
func linkTTL(goos string, forBrowser bool) time.Duration {
	if forBrowser && goos == "linux" {
		return shortLoginTTL
	}
	return loginTTL
}

// Handler serves the UI and the API, with all protections.
func (s *Server) Handler() http.Handler { return s.handler }

// Close releases the port of a server that is not going to serve.
func (s *Server) Close() error { return s.ln.Close() }

// ListenAndServe serves until ctx ends. It returns nil after a clean stop.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if !s.served.CompareAndSwap(false, true) {
		return errors.New("server: already served")
	}
	defer s.ln.Close()

	info := Info{Port: s.port, PID: os.Getpid()}
	if s.host != "127.0.0.1" {
		info.Host = s.host
	}
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	path := filepath.Join(s.home, infoFile)
	if err := writeFile(path, b); err != nil {
		return fmt.Errorf("server: %w", err)
	}
	defer removeInfo(path, info)

	// Requests end with the server: event streams would otherwise never do.
	base, stopRequests := context.WithCancel(context.Background())
	defer stopRequests()
	hs := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		BaseContext:       func(net.Listener) context.Context { return base },
		ErrorLog:          log.New(logWriter(s.logf), "", 0),
	}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(s.ln) }()
	select {
	case err := <-done:
		return fmt.Errorf("server: %w", err)
	case <-ctx.Done():
	}
	stopRequests()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hs.Shutdown(shutdown); err != nil {
		hs.Close()
	}
	<-done
	return nil
}

type logWriter func(format string, args ...any)

func (w logWriter) Write(p []byte) (int, error) {
	w("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// removeInfo deletes server.json unless another server has replaced it.
func removeInfo(path string, mine Info) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var got Info
	if json.Unmarshal(b, &got) == nil && got == mine {
		os.Remove(path)
	}
}

// loadAPIToken returns the token in <home>/api-token, creating it if needed.
func loadAPIToken(home string) (string, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(home, apiTokenFile)
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if t := strings.TrimSpace(string(b)); len(t) >= 32 {
			return t, app.MakePrivate(path)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	t := newToken()
	return t, writeFile(path, []byte(t))
}

// writeFile replaces path atomically with a file only the user can read.
func writeFile(path string, data []byte) error {
	f, err := app.CreatePrivate(filepath.Join(filepath.Dir(path), ".tmp-"+crypto.RandomHex(8)))
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails harmlessly after the rename
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
