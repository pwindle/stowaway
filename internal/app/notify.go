package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	noticeTimeout = 20 * time.Second
	remindAfter   = 7 * 24 * time.Hour
)

// notice is what the user was told about one kind of problem.
type notice struct {
	Since time.Time `json:"since"`         // when it was first seen
	Told  time.Time `json:"told,omitzero"` // when the user was last told
}

// notable are the problems worth interrupting somebody for, once they have
// lasted a while: a laptop is often offline for a day. The text goes to web
// services, so unlike that of the status page it has no details.
var notable = map[string]struct {
	after time.Duration
	text  string
}{
	ProblemVerifyFailed:    {0, "a check found damage in the backup"},
	ProblemSuspicious:      {0, "most files vanished or changed at once"},
	ProblemVanished:        {0, "something else deleted backups from the storage"},
	ProblemCopyHasMore:     {0, "backups are missing that a copy still has"},
	ProblemStale:           {0, "there has been no good backup for days"},
	ProblemNeverBackedUp:   {48 * time.Hour, "nothing has been backed up yet"},
	ProblemLastFailed:      {24 * time.Hour, "backups keep failing"},
	ProblemDestinationDown: {24 * time.Hour, "a storage destination does not work"},
	ProblemDegraded:        {7 * 24 * time.Hour, "a storage destination still lacks data"},
	ProblemUnverified:      {0, "the stored data has not been checked for weeks"},
	ProblemCopyDamaged:     {0, "a copy of the backup is damaged"},
	ProblemCopyDown:        {3 * 24 * time.Hour, "a copy of the backup cannot be brought up to date"},
	ProblemCopyStale:       {0, "a copy of the backup has not been connected for weeks"},
	ProblemAlmostFull:      {0, "the storage is almost full"},
	ProblemOverBudget:      {0, "storage costs more than your budget"},
}

func (n Notify) validate() error {
	if n.URL == "" {
		return nil
	}
	u, err := url.Parse(n.URL)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("the address for notifications must start with https:// or http://")
	}
	return nil
}

// dueNotices says which problems to report now, and what to remember if that
// works.
func dueNotices(known map[string]notice, codes []string, now time.Time) (due []string, next map[string]notice) {
	next = map[string]notice{}
	for _, c := range codes {
		p, ok := notable[c]
		if _, seen := next[c]; seen || !ok {
			continue
		}
		n := known[c]
		if n.Since.IsZero() || n.Since.After(now) {
			n = notice{Since: now}
		}
		if now.Sub(n.Since) >= p.after && (n.Told.IsZero() || since(now, n.Told) >= remindAfter) {
			due = append(due, c)
		}
		next[c] = n
	}
	return due, next
}

// report tells the user about problems that have lasted.
func (a *App) report(ctx context.Context) {
	cfg, err := a.config()
	if err != nil {
		return
	}
	s, err := a.Status(ctx)
	if err != nil {
		return
	}
	now, known := a.now(), a.loadState().Notices
	due, next := dueNotices(known, s.Codes, now)
	if len(due) > 0 && (cfg.Notify.Desktop || cfg.Notify.URL != "") {
		var long, short []string
		for i, c := range s.Codes {
			if slices.Contains(due, c) {
				long = append(long, s.Problems[i])
			}
		}
		for _, c := range due {
			short = append(short, notable[c].text)
		}
		err := a.notify(ctx, cfg.Notify, "Your backup needs attention", strings.Join(long, "\n"), sentence(strings.Join(short, "; ")))
		if err != nil {
			a.logf("notification: %v", err)
		} else {
			for _, c := range due {
				next[c] = notice{Since: next[c].Since, Told: now}
			}
		}
	}
	if fmt.Sprint(known) != fmt.Sprint(next) {
		a.updateState(func(st *state) { st.Notices = next })
	}
}

// notify succeeds if any way of reaching the user works.
func (a *App) notify(ctx context.Context, n Notify, title, long, short string) error {
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	var errs []error
	sent := false
	try := func(err error) {
		sent = sent || err == nil
		errs = append(errs, err)
	}
	if n.URL != "" {
		try(post(ctx, n.URL, title, short))
	}
	if n.Desktop {
		try(a.desktop(ctx, title, long))
	}
	if sent {
		return nil
	}
	return errors.Join(errs...)
}

// post sends a message to a web service.
func post(ctx context.Context, address, title, text string) error {
	host, _ := os.Hostname()
	text = fmt.Sprintf("%s (Stowaway on %s)", text, host)
	u, err := url.Parse(address)
	if err != nil {
		return errors.New("the address for notifications is not valid")
	}
	body, typ := []byte(text), "text/plain; charset=utf-8"
	// These two take nothing but their own format.
	switch h := u.Hostname(); {
	case h == "hooks.slack.com":
		body, _ = json.Marshal(map[string]string{"text": title + ": " + text})
		typ = "application/json"
	case (h == "discord.com" || h == "discordapp.com") && strings.HasPrefix(u.Path, "/api/webhooks/"):
		body, _ = json.Marshal(map[string]string{"content": title + ": " + text})
		typ = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address for notifications is not valid")
	}
	req.Header.Set("Content-Type", typ)
	req.Header.Set("Title", title) // for ntfy
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the address may contain a token
		}
		return fmt.Errorf("sending to %s: %w", u.Host, err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s answered %s", u.Host, resp.Status)
	}
	return nil
}

// TestNotify sends a test message with the given settings. Unlike a real one it
// has to arrive every way.
func (a *App) TestNotify(ctx context.Context, n Notify) error {
	if err := n.validate(); err != nil {
		return err
	}
	if n.URL == "" && !n.Desktop {
		return errors.New("notifications are turned off")
	}
	const title, text = "Stowaway test", "Notifications work."
	var errs []error
	if n.URL != "" {
		errs = append(errs, a.notify(ctx, Notify{URL: n.URL}, title, text, text))
	}
	if n.Desktop {
		errs = append(errs, a.notify(ctx, Notify{Desktop: true}, title, text, text))
	}
	return errors.Join(errs...)
}
