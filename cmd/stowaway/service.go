package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/server"
	"stowaway/internal/update"
	"stowaway/internal/window"
)

// The background service holds serve.lock for as long as it runs, which keeps
// a second one from starting and tells clients whether server.json is current.
const (
	serveLockFile = "serve.lock"
	serveLogFile  = "serve.log"
)

type service struct {
	base, token string
	PID         int
}

// findService returns the running service of home, or nil.
func findService(ctx context.Context, home string) *service {
	// Without the lock check, the token could be sent to whatever took over the
	// port of a service that crashed.
	if release, err := lockFile(filepath.Join(home, serveLockFile)); err == nil {
		release()
		return nil
	}
	var info server.Info
	b, err := os.ReadFile(filepath.Join(home, "server.json"))
	if err != nil || json.Unmarshal(b, &info) != nil || info.Port <= 0 {
		return nil
	}
	token, err := os.ReadFile(filepath.Join(home, "api-token"))
	if err != nil {
		return nil
	}
	host := info.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return &service{base: "http://" + net.JoinHostPort(host, strconv.Itoa(info.Port)), token: strings.TrimSpace(string(token)), PID: info.PID}
}

func (s *service) call(ctx context.Context, method, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var body io.Reader
	if method != http.MethodGet {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-Stowaway", "1")
	req.Header.Set("Content-Type", "application/json")
	// The token must not travel through a proxy.
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the service answered %s", res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

func (s *service) status(ctx context.Context) (*app.Status, error) {
	var st app.Status
	if err := s.call(ctx, http.MethodGet, "/api/status", &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// loginURL asks for a login link; forBrowser if it is passed on to a browser
// at once, which allows a shorter lifetime.
func (s *service) loginURL(ctx context.Context, forBrowser bool) (string, error) {
	route := "/api/login-link"
	if forBrowser {
		route += "?browser=1"
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := s.call(ctx, http.MethodPost, route, &out); err != nil {
		return "", fmt.Errorf("asking the service for a login link: %w", err)
	}
	// Only ever open an address on this computer.
	if !strings.HasPrefix(out.URL, s.base+"/") && !strings.HasPrefix(out.URL, "http://localhost:") && !strings.HasPrefix(out.URL, "http://[::1]:") {
		return "", errors.New("the service returned an unexpected login link")
	}
	return out.URL, nil
}

func (c *cli) serve(f *flags, args []string) error {
	background := f.Bool("background", false, "start the service and return")
	addr := f.String("addr", "", "listen on this loopback `address` (default 127.0.0.1:7878)")
	noTray := f.Bool("no-tray", false, "show no icon next to the clock (Windows)")
	home := f.String("home", "", "keep settings in this `folder` instead of $STOWAWAY_HOME or the usual one")
	if err := f.none(args); err != nil {
		return err
	}
	if *addr != "" {
		if _, _, err := net.SplitHostPort(*addr); err != nil {
			return usagef("--addr is written as host:port, for example 127.0.0.1:7878.")
		}
	}
	if !*background {
		return c.serveAndUpdate(*home, *addr, !*noTray)
	}
	a, err := app.Open(*home) // "" is the default
	if err != nil {
		return err
	}
	a.Close()
	svc, started, err := c.startService(a.Home(), *addr)
	if err != nil {
		return err
	}
	if started {
		c.note("The service is running (process %d). Open it with \"stowaway ui\".", svc.PID)
	} else {
		c.note("The service was already running (process %d).", svc.PID)
	}
	return nil
}

// serveAndUpdate runs the service. If it ended to make room for a new version,
// it starts that one.
func (c *cli) serveAndUpdate(home, addr string, icon bool) error {
	u, r, names, err := c.serveOnce(home, addr, icon)
	if err != nil || r == nil {
		return err
	}
	return c.putInPlace(u, names, r.Version, addr, true)
}

// serveOnce runs the service until it is told to stop. If r is not nil, that is an
// update to install now, with the files in names.
func (c *cli) serveOnce(home, addr string, icon bool) (u *updater, r *update.Release, names []string, err error) {
	a, err := app.Open(home) // "" is the default
	if err != nil {
		return nil, nil, nil, err
	}
	defer a.Close()
	if err := os.MkdirAll(a.Home(), 0o700); err != nil {
		return nil, nil, nil, err
	}
	release, err := lockFile(filepath.Join(a.Home(), serveLockFile))
	for i := 0; err != nil && i < 10; i++ { // a client may be checking the lock
		time.Sleep(50 * time.Millisecond)
		release, err = lockFile(filepath.Join(a.Home(), serveLockFile))
	}
	if err != nil {
		return nil, nil, nil, exitStatus{exitBusy, "The service is already running. Open it with \"stowaway ui\"."}
	}
	defer release()
	// The file of a service that crashed names a port that may belong to
	// another program now, which must not be sent the token.
	if err := os.Remove(filepath.Join(a.Home(), "server.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, err
	}

	logf := func(format string, args ...any) {
		c.note("%s %s", time.Now().Format("2006-01-02 15:04:05"), escape(fmt.Sprintf(format, args...)))
	}
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	u = newUpdater(a.Home())
	srv, err := server.New(server.ForApp(a), server.Options{Addr: addr, Home: a.Home(), Logf: logf, Quit: cancel, Updates: u})
	if err != nil {
		return nil, nil, nil, err
	}
	u.mode = func() string { return a.Config().Updates }
	u.idle = func() bool { st, err := a.Status(ctx); return err == nil && st.Running == nil }
	u.watched, u.open = srv.Watched, srv.Open
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	go logProblems(events, logf)
	scheduler := make(chan struct{})
	go func() {
		defer close(scheduler)
		if err := a.RunSchedule(ctx); err != nil && ctx.Err() == nil {
			logf("scheduled backups stopped: %v", err)
		}
	}()
	defer func() { cancel(); <-scheduler }()
	updates := make(chan struct{})
	go func() {
		defer close(updates)
		r, names = u.run(ctx, logf)
		if r != nil {
			cancel()
		}
	}()
	if icon {
		go showTray(ctx, a, u, srv.LoginURL, cancel, logf)
	}
	go refreshInstall(u, logf)

	// The login link signs a browser in, so it is shown on a terminal only,
	// never written to a log.
	if c.errTTY {
		c.note("Stowaway is running. Open %s (valid for two minutes), or run \"stowaway ui\". Press Ctrl-C to stop.", srv.LoginURL())
	} else {
		logf("Stowaway is running at %s", srv.URL())
	}
	if err := srv.ListenAndServe(ctx); err != nil {
		return nil, nil, nil, err
	}
	cancel()
	<-updates
	return u, r, names, nil
}

// logProblems records what keeps backups from running, as nobody may be looking
// at the UI. A problem that stays is recorded once.
func logProblems(events <-chan app.Event, logf func(string, ...any)) {
	last := ""
	for e := range events {
		switch d := e.Data.(type) {
		case app.Job:
			if d.State == app.JobFailed {
				logf("%s failed: %s", d.Kind, d.Error)
			}
		case string:
			if strings.HasPrefix(d, "schedule: ") && d != last {
				last = d
				logf("%s", d)
			}
		}
	}
}

// startService makes sure a background service is running.
func (c *cli) startService(home, addr string) (svc *service, started bool, err error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, false, err
	}
	return startService(c.ctx, exe, home, addr, startTimeout)
}

func startService(ctx context.Context, exe, home, addr string, patience time.Duration) (svc *service, started bool, err error) {
	answering := func() *service {
		s := findService(ctx, home)
		if s == nil {
			return nil
		}
		if _, err := s.status(ctx); err != nil {
			return nil
		}
		return s
	}
	if s := answering(); s != nil {
		return s, false, nil
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, false, err
	}
	logPath := filepath.Join(home, serveLogFile)
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, false, err
	}
	defer log.Close()
	if err := app.MakePrivate(logPath); err != nil { // it names files that could not be read
		return nil, false, err
	}
	args := []string{"serve"}
	if addr != "" {
		args = append(args, "--addr", addr)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = append(os.Environ(), "STOWAWAY_HOME="+home)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("starting the service: %w", err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	failed := fmt.Errorf("the service did not start; see %s", logPath)
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-exited:
			return nil, false, failed
		case <-time.After(150 * time.Millisecond):
		}
		if s := answering(); s != nil {
			return s, true, nil
		}
	}
	cmd.Process.Kill() // it would be in the way of the next one
	<-exited
	return nil, false, failed
}

func (c *cli) ui(f *flags, args []string) error {
	printOnly := f.Bool("print", false, "print the login link instead of opening the page")
	inBrowser := f.Bool("browser", false, "open an ordinary browser tab, not a window of its own")
	forWindow := f.Bool("for-window", false, "print what the window needs, as JSON")
	if err := f.none(args); err != nil {
		return err
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	home := a.Home()
	a.Close()
	svc, _, err := c.startService(home, "")
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if !*printOnly && !*inBrowser && !*forWindow && openWindow(filepath.Dir(exe), home) {
		c.note("Opened Stowaway.")
		return nil
	}
	url, err := svc.loginURL(c.ctx, !*printOnly)
	if err != nil {
		return err
	}
	if *forWindow {
		return c.printJSON(map[string]string{"url": url, "home": home})
	}
	if *printOnly {
		c.say("%s", url)
		return nil
	}
	own := false
	if *inBrowser {
		err = openBrowser(url)
	} else {
		own, err = openPage(url)
	}
	if err != nil {
		// The first link may have been made to expire quickly.
		if url, err = svc.loginURL(c.ctx, false); err != nil {
			return err
		}
		c.note("Could not open a browser. Open this link within two minutes:")
		c.say("%s", url)
		return nil
	}
	if own {
		c.note("Opened Stowaway. For an ordinary browser tab, use \"stowaway ui --browser\".")
		return nil
	}
	c.note("Opened Stowaway in your browser.")
	return nil
}

// openWindow has the launcher in dir show the page in its own window. It returns
// false where there is none, and the page opens in the browser.
func openWindow(dir, home string) bool {
	launcher := filepath.Join(dir, update.Launcher)
	if _, err := os.Stat(launcher); runtime.GOOS != "windows" || err != nil {
		return false
	}
	cmd := exec.Command(launcher, window.Command)
	cmd.Env = append(os.Environ(), "STOWAWAY_HOME="+home)
	if cmd.Start() != nil {
		return false
	}
	go cmd.Wait()
	return true
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Run()
}

func (c *cli) autostart(f *flags, args []string) error {
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] != "on" && pos[0] != "off" && pos[0] != "status" {
		return usagef("Use \"autostart on\", \"autostart off\" or \"autostart status\".")
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	defer a.Close()
	if pos[0] != "status" {
		if err := a.SetAutostart(pos[0] == "on"); err != nil {
			return err
		}
	}
	on, err := a.Autostart()
	if err != nil {
		return err
	}
	switch {
	case *asJSON:
		return c.printJSON(map[string]bool{"enabled": on})
	case on:
		c.say("The service starts when you log in.")
	default:
		c.say("The service does not start by itself.")
	}
	return nil
}
