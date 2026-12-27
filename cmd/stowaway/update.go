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
	"stowaway/internal/tray"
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
	// Announce is what the next service tells the user, who started an update
	// from the icon and has seen the icon go away since.
	Announce string `json:"announce,omitempty"`
}

// updater looks for new versions and installs them when nobody is disturbed.
type updater struct {
	home, exe string
	src       update.Source
	has       bool // there is a source
	can       bool // this copy can replace itself

	mode    func() string // app.UpdatesAuto and so on
	idle    func() bool   // no job is running
	watched func() bool   // somebody seems to use the page
	open    func() bool   // the page is open right now

	mu      sync.Mutex
	st      updateState
	found   *update.Release // newer than this one
	since   time.Time       // when it was found
	after   time.Time       // do not try again before
	busy    string
	wanted  bool // the user asked for it
	reopen  bool // and is looking at the page
	tell    bool // or used the icon, and is told how it went
	asking  bool // the user is being asked whether to install it
	wake    chan struct{}
	changed func()
}

func newUpdater(home string) *updater {
	u := &updater{home: home, wake: make(chan struct{}, 1), changed: func() {}}
	no := func() bool { return false }
	u.mode, u.idle, u.watched, u.open = func() string { return app.UpdatesOff }, no, no, no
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
	how, idle, watched := u.mode(), u.idle(), u.watched()
	u.mu.Lock()
	defer u.mu.Unlock()
	s := server.UpdateStatus{Version: repo.Version, Source: u.has, CanInstall: u.can, Checked: u.st.Checked, Busy: u.busy, Failed: u.st.Failed, Error: u.st.Error}
	if u.found != nil {
		s.Available, s.Notes, s.Date = u.found.Version, u.found.Notes, u.found.Date
		s.Waiting = u.waiting(how, idle, watched)
	}
	return s
}

// due reports whether the version found is to be installed as soon as no job is
// running. The caller holds u.mu.
func (u *updater) due(how string, watched bool) bool {
	if u.found == nil || !u.can {
		return false
	}
	return u.wanted || u.auto(how) && !u.asking && time.Now().After(u.after) && (!watched || time.Since(u.since) > waitForPage)
}

// auto reports whether the version found gets installed without being asked for.
func (u *updater) auto(how string) bool {
	return how == app.UpdatesAuto && u.st.Failed != u.found.Version
}

// waiting is server.UpdateStatus.Waiting. The caller holds u.mu.
func (u *updater) waiting(how string, idle, watched bool) string {
	switch {
	case !u.can || u.busy != "" && u.busy != "waiting" || !u.wanted && !u.auto(how):
		return ""
	case u.due(how, watched):
		if !idle {
			return "job"
		}
		return ""
	case u.asking || !time.Now().After(u.after):
		return "later"
	}
	return "page"
}

// ask keeps a version from being installed by itself while the user is asked
// about it.
func (u *updater) ask(asking bool) {
	u.mu.Lock()
	u.asking = asking
	u.mu.Unlock()
}

// putOff leaves the version found for a day, unless the user asks for it.
func (u *updater) putOff() {
	u.mu.Lock()
	u.after = time.Now().Add(checkEvery)
	u.mu.Unlock()
}

// installFromIcon is InstallUpdate for the icon, which has no page to show how
// it goes.
func (u *updater) installFromIcon() error {
	u.mu.Lock()
	u.tell = true
	u.mu.Unlock()
	err := u.InstallUpdate(u.open())
	if err != nil {
		u.mu.Lock()
		u.tell = false
		u.mu.Unlock()
	}
	return err
}

// announcement returns what to tell the user after an update, once.
func (u *updater) announcement() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	text := u.st.Announce
	if text != "" {
		u.st.Announce = ""
		u.save()
	}
	return text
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
func (u *updater) run(ctx context.Context, logf func(string, ...any)) (*update.Release, []string) {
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
		how := u.mode()
		if how != app.UpdatesOff && time.Now().After(next) {
			next = time.Now().Add(checkEvery + rand.N(time.Hour))
			if err := u.CheckUpdates(ctx); err != nil && ctx.Err() == nil {
				next = time.Now().Add(time.Hour + rand.N(time.Hour))
			}
		}
		watched := u.watched()
		u.mu.Lock()
		r, do := u.found, u.due(how, watched)
		u.mu.Unlock()
		if !do || !u.idle() {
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
		u.mu.Lock()
		if u.tell {
			go tray.Tell("Stowaway", fmt.Sprintf("Version %s could not be installed, and nothing was changed: %v", r.Version, err))
		}
		u.tell = false
		u.mu.Unlock()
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
	u.mu.Lock()
	tell := u.tell
	if tell {
		u.st.Announce = fmt.Sprintf("Stowaway is now version %s.", version)
		u.save()
	}
	u.mu.Unlock()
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
			u.st.Failed, u.st.Error, u.st.Announce = "", "", "" // the new service has read it
			u.save()
			u.mu.Unlock()
			if reopen && !openWindow(u.dir(), u.home) {
				if link, err := svc.loginURL(ctx, true); err == nil {
					openBrowser(link)
				}
			}
			return nil
		}
		err = errors.Join(err, update.Undo(u.dir(), names))
	}
	err = fmt.Errorf("version %s was not installed, and the previous one is back: %w", version, err)
	if tell {
		u.mu.Lock()
		u.st.Announce = fmt.Sprintf("Version %s did not work on this computer, so the previous one was put back. Your backups are not affected.", version)
		u.mu.Unlock()
	}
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
