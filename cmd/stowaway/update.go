package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/repo"
	"stowaway/internal/server"
	"stowaway/internal/update"
)

const (
	updateFile    = "update.json"
	checkEvery    = 24 * time.Hour
	checkFirst    = 3 * time.Minute // after starting, at most
	waitForPage   = 24 * time.Hour  // an open page puts an update off this long
	startTimeout  = 20 * time.Second
	updateTimeout = 90 * time.Second // for a new version to answer: virus scanners look at it first
)

// updateState is what has to outlive the service.
type updateState struct {
	Checked time.Time `json:"checked,omitzero"`
	// Failed is a version that did not start here and was taken back. It is not
	// tried again by itself.
	Failed string `json:"failed,omitempty"`
	Error  string `json:"error,omitempty"`
}

// updater looks for new versions and installs them when nobody is disturbed.
type updater struct {
	home, exe string
	src       update.Source
	has       bool // there is a source
	can       bool // this copy can replace itself

	mu      sync.Mutex
	st      updateState
	found   *update.Release // newer than this one
	since   time.Time       // when it was found
	after   time.Time       // do not try again before
	busy    string
	wanted  bool // the user asked for it
	reopen  bool // and is looking at the page
	wake    chan struct{}
	changed func()
}

func newUpdater(home string) *updater {
	u := &updater{home: home, wake: make(chan struct{}, 1), changed: func() {}}
	u.exe, _ = os.Executable()
	if real, err := filepath.EvalSymlinks(u.exe); err == nil {
		u.exe = real
	}
	u.src, u.has = update.DefaultSource()
	u.can = u.has && update.CanInstall(u.exe)
	if b, err := os.ReadFile(filepath.Join(home, updateFile)); err == nil {
		json.Unmarshal(b, &u.st)
	}
	return u
}

func (u *updater) dir() string { return filepath.Dir(u.exe) }

func (u *updater) save() {
	if b, err := json.Marshal(u.st); err == nil {
		app.WritePrivate(filepath.Join(u.home, updateFile), b)
	}
}

// Updates describes the state to the page.
func (u *updater) Updates() server.UpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := server.UpdateStatus{Version: repo.Version, Source: u.has, CanInstall: u.can, Checked: u.st.Checked, Busy: u.busy, Failed: u.st.Failed, Error: u.st.Error}
	if u.found != nil {
		s.Available, s.Notes, s.Date = u.found.Version, u.found.Notes, u.found.Date
	}
	return s
}

var errNoSource = errors.New("this copy of Stowaway was made without a place to get updates from")

// CheckUpdates asks for the newest version now.
func (u *updater) CheckUpdates(ctx context.Context) error {
	if !u.has {
		return errNoSource
	}
	r, err := u.src.Latest(ctx)
	u.mu.Lock()
	defer u.mu.Unlock()
	defer u.changed()
	if err != nil {
		u.st.Error = err.Error()
		return err
	}
	u.st.Checked = time.Now()
	if u.st.Failed == "" {
		u.st.Error = ""
	}
	if !update.Newer(r.Version, repo.Version) {
		u.found = nil
	} else if u.found == nil || u.found.Version != r.Version {
		u.found, u.since = r, time.Now()
	}
	if u.st.Failed != "" && (u.found == nil || u.found.Version != u.st.Failed) {
		u.st.Failed, u.st.Error = "", ""
	}
	u.save()
	return nil
}

// InstallUpdate installs the version found as soon as no job is running. With
// reopen, the page is opened again afterwards.
func (u *updater) InstallUpdate(reopen bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case !u.can:
		return errors.New("this copy cannot replace itself; download the new version instead")
	case u.found == nil:
		return errors.New("there is no newer version")
	}
	u.wanted, u.reopen, u.busy = true, reopen, "waiting"
	select {
	case u.wake <- struct{}{}:
	default:
	}
	return nil
}

// run looks for updates until ctx ends. When one is ready to be put in place, it
// returns it and the names of its files.
func (u *updater) run(ctx context.Context, mode func() string, idle, watched func() bool, logf func(string, ...any)) (*update.Release, []string) {
	if !u.has {
		return nil, nil
	}
	next := time.Now().Add(rand.N(checkFirst))
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, nil
		case <-tick.C:
		case <-u.wake:
		}
		how := mode()
		if how != app.UpdatesOff && time.Now().After(next) {
			next = time.Now().Add(checkEvery + rand.N(time.Hour))
			if err := u.CheckUpdates(ctx); err != nil && ctx.Err() == nil {
				next = time.Now().Add(time.Hour + rand.N(time.Hour))
			}
		}
		u.mu.Lock()
		r := u.found
		do := r != nil && u.can && (u.wanted || how == app.UpdatesAuto && u.st.Failed != r.Version && time.Now().After(u.after) &&
			(!watched() || time.Since(u.since) > waitForPage))
		u.mu.Unlock()
		if !do || !idle() {
			continue
		}
		u.set("downloading")
		names, err := u.fetch(ctx, r)
		if err == nil {
			u.set("installing")
			logf("installing version %s", r.Version)
			return r, names
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		logf("the update to %s failed: %v", r.Version, err)
		if errors.Is(err, errNotStarting) {
			u.fail(r.Version, err)
			continue
		}
		u.mu.Lock() // the network may be better later
		u.st.Error, u.busy, u.wanted, u.after = err.Error(), "", false, time.Now().Add(time.Hour)
		u.mu.Unlock()
	}
}

var errNotStarting = errors.New("the new version does not start")

func (u *updater) set(busy string) {
	u.mu.Lock()
	u.busy = busy
	u.mu.Unlock()
	u.changed()
}

func (u *updater) fail(version string, err error) {
	u.mu.Lock()
	u.st.Failed, u.st.Error = version, err.Error()
	u.busy, u.wanted = "", false
	u.save()
	u.mu.Unlock()
	u.changed()
}

// fetch downloads r, and makes sure that the program in it starts here before
// anything is replaced.
func (u *updater) fetch(ctx context.Context, r *update.Release) ([]string, error) {
	names, err := u.src.Download(ctx, r, u.dir())
	if err != nil {
		return nil, err
	}
	return names, runsAs(ctx, update.Staged(u.dir(), update.Program), r.Version)
}

// runsAs starts the program at path to see whether it is the wanted version.
func runsAs(ctx context.Context, path, version string) error {
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version", "--json")
	hide(cmd)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: %w", errNotStarting, err)
	}
	var v struct{ Version string }
	if json.Unmarshal(out, &v) != nil || v.Version != version {
		return fmt.Errorf("%w as it should: it says it is %q, not %q", errNotStarting, v.Version, version)
	}
	return nil
}

// putInPlace puts the downloaded files in place while no service runs, and starts
// the service again if there was one. If the new version does not get as far as
// answering, the old one comes back.
func (c *cli) putInPlace(u *updater, names []string, version, addr string, restart bool) error {
	ctx := context.WithoutCancel(c.ctx) // half an update is worse than a late one
	err := update.Swap(u.dir(), names)
	if err == nil {
		var svc *service
		if !restart {
			err = runsAs(ctx, u.exe, version)
		} else if svc, _, err = startService(ctx, u.exe, u.home, addr, updateTimeout); err == nil {
			var st *app.Status
			if st, err = svc.status(ctx); err == nil && st.Version != version {
				err = fmt.Errorf("version %s runs instead", st.Version)
			}
		}
		if err == nil {
			u.mu.Lock()
			reopen := u.reopen
			u.st.Failed, u.st.Error = "", ""
			u.save()
			u.mu.Unlock()
			if reopen {
				if link, err := svc.loginURL(ctx, true); err == nil {
					openBrowser(link)
				}
			}
			return nil
		}
		err = errors.Join(err, update.Undo(u.dir(), names))
	}
	err = fmt.Errorf("version %s was not installed, and the previous one is back: %w", version, err)
	u.fail(version, err)
	if restart {
		if _, _, serr := startService(ctx, u.exe, u.home, addr, startTimeout); serr != nil {
			err = errors.Join(err, serr)
		}
	}
	return err
}

func (c *cli) update(f *flags, args []string) error {
	check := f.Bool("check", false, "only say whether there is a newer version")
	if err := f.none(args); err != nil {
		return err
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	home := a.Home()
	a.Close()
	u := newUpdater(home)
	if err := u.CheckUpdates(c.ctx); err != nil {
		return err
	}
	r := u.found
	if r == nil {
		c.say("Version %s is the newest.", repo.Version)
		return nil
	}
	c.say("Version %s is available. This is %s.", r.Version, repo.Version)
	if r.Notes != "" {
		c.say("%s", escape(r.Notes))
	}
	if *check {
		return nil
	}
	if !u.can {
		return errors.New("this copy cannot replace itself, because the installer did not put it here; download the new version instead")
	}
	names, err := u.fetch(c.ctx, r)
	if err != nil {
		return err
	}
	stopped, addr, err := c.stopService(home)
	if err != nil {
		return err
	}
	if err := c.putInPlace(u, names, r.Version, addr, stopped); err != nil {
		return err
	}
	c.say("Version %s is installed.", r.Version)
	return nil
}

// stopService ends the background service, if there is one, and waits for it.
func (c *cli) stopService(home string) (stopped bool, addr string, err error) {
	svc := findService(c.ctx, home)
	if svc == nil {
		// Without server.json it may be starting right now.
		release, err := lockFile(filepath.Join(home, serveLockFile))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, "", errors.New("the service is starting or does not answer; try again in a moment")
		}
		if err == nil {
			release()
		}
		return false, "", nil
	}
	if err := svc.call(c.ctx, http.MethodPost, "/api/quit", &struct{}{}); err != nil {
		return false, "", fmt.Errorf("stopping the service: %w", err)
	}
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if release, err := lockFile(filepath.Join(home, serveLockFile)); err == nil {
			release()
			return true, strings.TrimPrefix(svc.base, "http://"), nil
		}
		if c.ctx.Err() != nil {
			return false, "", c.ctx.Err()
		}
	}
	return false, "", errors.New("the service has not stopped after a minute")
}

func (c *cli) stop(f *flags, args []string) error {
	asJSON := f.json()
	if err := f.none(args); err != nil {
		return err
	}
	a, err := c.open(false)
	if err != nil {
		return err
	}
	home := a.Home()
	a.Close()
	stopped, _, err := c.stopService(home)
	if err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(map[string]bool{"stopped": stopped})
	}
	if stopped {
		c.say("The service has stopped. Nothing is backed up by itself until it runs again.")
	} else {
		c.say("The service is not running.")
	}
	return nil
}
