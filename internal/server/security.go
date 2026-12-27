package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"mime"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "stowaway_session"
	keyHeader     = "X-Stowaway-Key"
	csrfHeader    = "X-Stowaway"

	maxBody = 1 << 20

	loginTTL       = 2 * time.Minute
	shortLoginTTL  = 30 * time.Second
	ticketTTL      = 10 * time.Minute
	sessionIdle    = 24 * time.Hour
	sessionMax     = 7 * 24 * time.Hour
	maxSessions    = 64
	maxLoginTokens = 32
	maxTickets     = 256

	maxFailures   = 10
	failureWindow = time.Minute

	csp = "default-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
)

// newToken returns 256 random bits in hex.
func newToken() string {
	var b [32]byte
	rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

type digest = [sha256.Size]byte

func hashOf(token string) digest { return sha256.Sum256([]byte(token)) }

// session is one signed-in browser: it is found by the hash of its cookie, and
// key is the hash of the other half, which only the page itself holds.
type session struct {
	created, used time.Time
	key           digest
}

// ticket lets the browser of one session download one thing without the key.
type ticket struct {
	session, target digest
	expires         time.Time
}

// limiter counts recent failures. It is guarded by auth.mu.
type limiter []time.Time

func (l *limiter) blocked(now time.Time) bool {
	for len(*l) > 0 && now.Sub((*l)[0]) >= failureWindow {
		*l = (*l)[1:]
	}
	return len(*l) >= maxFailures
}

func (l *limiter) fail(now time.Time) { *l = append(*l, now) }

// auth keeps the secrets of the server in memory. Tokens are stored and looked
// up by their SHA-256, so that timing says nothing about their value.
type auth struct {
	api digest
	now func() time.Time // replaced by tests

	mu       sync.Mutex
	logins   map[digest]time.Time // expiry
	sessions map[digest]session
	tickets  map[digest]ticket
	// Separate, so that a browser cannot lock out the CLI.
	loginFails, bearerFails limiter
}

func newAuth(apiToken string) *auth {
	return &auth{
		api:      hashOf(apiToken),
		now:      time.Now,
		logins:   map[digest]time.Time{},
		sessions: map[digest]session{},
		tickets:  map[digest]ticket{},
	}
}

func (a *auth) newLoginToken(ttl time.Duration) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for k, exp := range a.logins {
		if !now.Before(exp) {
			delete(a.logins, k)
		}
	}
	for len(a.logins) >= maxLoginTokens {
		var oldest digest
		var t time.Time
		for k, exp := range a.logins {
			if t.IsZero() || exp.Before(t) {
				oldest, t = k, exp
			}
		}
		delete(a.logins, oldest)
	}
	token := newToken()
	a.logins[hashOf(token)] = now.Add(ttl)
	return token
}

// redeem uses up a login token and starts a session. A right token works even
// while wrong ones are being limited.
func (a *auth) redeem(token string) (cookie, key string, status int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	h := hashOf(token)
	exp, ok := a.logins[h]
	delete(a.logins, h)
	if !ok || !now.Before(exp) {
		if a.loginFails.blocked(now) {
			return "", "", http.StatusTooManyRequests
		}
		a.loginFails.fail(now)
		return "", "", http.StatusUnauthorized
	}
	for len(a.sessions) >= maxSessions {
		var oldest digest
		var t time.Time
		for k, s := range a.sessions {
			if t.IsZero() || s.used.Before(t) {
				oldest, t = k, s.used
			}
		}
		delete(a.sessions, oldest)
	}
	cookie, key = newToken(), newToken()
	a.sessions[hashOf(cookie)] = session{created: now, used: now, key: hashOf(key)}
	return cookie, key, http.StatusOK
}

// findSession looks for a live session among the cookies of r that passes proof,
// and marks it used. a.mu must be held.
func (a *auth) findSession(r *http.Request, proof func(id digest, s session) bool) (digest, bool) {
	now := a.now()
	// A browser may send several cookies of this name, set by other local ports.
	for _, c := range r.CookiesNamed(sessionCookie) {
		id := hashOf(c.Value)
		s, ok := a.sessions[id]
		if !ok {
			continue
		}
		if now.Sub(s.used) >= sessionIdle || now.Sub(s.created) >= sessionMax {
			delete(a.sessions, id)
			continue
		}
		if !proof(id, s) {
			continue
		}
		s.used = now
		a.sessions[id] = s
		return id, true
	}
	return digest{}, false
}

// usedWithin reports whether a browser made a request lately.
func (a *auth) usedWithin(d time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.sessions {
		if a.now().Sub(s.used) < d {
			return true
		}
	}
	return false
}

// validSession needs both halves: the cookie, and the key issued with it.
func (a *auth) validSession(r *http.Request) (digest, bool) {
	key := hashOf(r.Header.Get(keyHeader))
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.findSession(r, func(_ digest, s session) bool {
		return subtle.ConstantTimeCompare(key[:], s.key[:]) == 1
	})
}

// hasCookie reports whether r belongs to a signed-in browser, which is enough to
// show it the page but not to use the API.
func (a *auth) hasCookie(r *http.Request) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.findSession(r, func(digest, session) bool { return true })
	return ok
}

// downloadTarget splits a URL into what a ticket is good for and the ticket. The
// query is normalised, because a browser may escape it differently.
func downloadTarget(u *url.URL) (target, token string, ok bool) {
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["ticket"]) > 1 {
		return "", "", false
	}
	token = q.Get("ticket")
	q.Del("ticket")
	return u.EscapedPath() + "?" + q.Encode(), token, true
}

func (a *auth) newTicket(id digest, target string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for k, t := range a.tickets {
		if !now.Before(t.expires) {
			delete(a.tickets, k)
		}
	}
	for len(a.tickets) >= maxTickets {
		var oldest digest
		var exp time.Time
		for k, t := range a.tickets {
			if exp.IsZero() || t.expires.Before(exp) {
				oldest, exp = k, t.expires
			}
		}
		delete(a.tickets, oldest)
	}
	token := newToken()
	a.tickets[hashOf(token)] = ticket{session: id, target: hashOf(target), expires: now.Add(ticketTTL)}
	return token
}

// validTicket accepts a ticket any number of times: download managers fetch a
// file in several requests.
func (a *auth) validTicket(r *http.Request) bool {
	target, token, ok := downloadTarget(r.URL)
	if !ok || token == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.tickets[hashOf(token)]
	if !ok || !a.now().Before(t.expires) || t.target != hashOf(target) {
		return false
	}
	_, ok = a.findSession(r, func(id digest, _ session) bool { return id == t.session })
	return ok
}

// bearer checks the API token. The right one always works, so that another
// program on this computer cannot lock out the CLI.
func (a *auth) bearer(token string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	got := hashOf(token)
	if subtle.ConstantTimeCompare(got[:], a.api[:]) == 1 {
		return http.StatusOK
	}
	now := a.now()
	if a.bearerFails.blocked(now) {
		return http.StatusTooManyRequests
	}
	a.bearerFails.fail(now)
	return http.StatusUnauthorized
}

type (
	bearerKey  struct{}
	sessionKey struct{} // the value is the digest of the session's cookie
)

// usedBearer reports whether the request was authenticated with the API token.
func usedBearer(r *http.Request) bool { return r.Context().Value(bearerKey{}) != nil }

// secure wraps everything the server does. api serves /api/ and only sees
// authenticated requests; static serves the rest and needs no session.
func (s *Server) secure(api, static http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		defer s.recoverPanic(w, r)

		if !s.allowedHost(r.Host) {
			writeError(w, http.StatusForbidden, "bad_request", "This address is not served here.")
			return
		}
		if r.ContentLength > maxBody {
			writeError(w, http.StatusRequestEntityTooLarge, "bad_request", "The request is too large.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)

		safe := r.Method == http.MethodGet || r.Method == http.MethodHead
		isAPI := r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/")
		if !safe && !csrfOK(r) {
			writeError(w, http.StatusForbidden, "unauthorized", "The request was refused because it did not come from the Stowaway page.")
			return
		}
		if !isAPI {
			if !safe {
				writeError(w, http.StatusMethodNotAllowed, "bad_request", "Method not allowed.")
				return
			}
			if r.URL.Path == "/" && r.URL.Query().Has("token") {
				s.login(w, r)
				return
			}
			static.ServeHTTP(w, r)
			return
		}

		// Browsers that say where a request comes from must say "here". Other
		// local ports count as the same site, so SameSite alone is not enough.
		if !fromHere(r) {
			writeError(w, http.StatusForbidden, "unauthorized", "Requests from other sites are refused.")
			return
		}
		if header := r.Header.Get("Authorization"); header != "" {
			scheme, token, _ := strings.Cut(header, " ")
			if !strings.EqualFold(scheme, "Bearer") {
				writeError(w, http.StatusUnauthorized, "unauthorized", "Not signed in.")
				return
			}
			if status := s.auth.bearer(token); status != http.StatusOK {
				writeAuthError(w, status)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), bearerKey{}, true))
		} else if id, ok := s.auth.validSession(r); ok {
			r = r.WithContext(context.WithValue(r.Context(), sessionKey{}, id))
		} else if r.Method != http.MethodGet || !s.auth.validTicket(r) {
			writeAuthError(w, http.StatusUnauthorized)
			return
		}
		api.ServeHTTP(w, r)
	})
}

func writeAuthError(w http.ResponseWriter, status int) {
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", strconv.Itoa(int(failureWindow/time.Second)))
		writeError(w, status, "unauthorized", "Too many failed attempts. Wait a minute and try again.")
		return
	}
	writeError(w, status, "unauthorized", "Not signed in. Open Stowaway again.")
}

func (s *Server) allowedHost(host string) bool {
	port := strconv.Itoa(s.port)
	return host == "127.0.0.1:"+port || strings.EqualFold(host, "localhost:"+port) ||
		host == net.JoinHostPort(s.host, port)
}

func fromHere(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

func csrfOK(r *http.Request) bool {
	if r.Header.Get(csrfHeader) != "1" {
		return false
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		return false
	}
	// r.Host has already passed allowedHost.
	for _, origin := range r.Header.Values("Origin") {
		if !strings.EqualFold(origin, "http://"+r.Host) {
			return false
		}
	}
	return true
}

// login trades the single-use token in the URL for a session: a cookie, and a
// key in the fragment, which stays in the browser.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	status := http.StatusUnauthorized
	// Another site must not be able to use up login attempts.
	if fromHere(r) && r.Method == http.MethodGet {
		var cookie, key string
		cookie, key, status = s.auth.redeem(r.URL.Query().Get("token"))
		if status == http.StatusOK {
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookie,
				Value:    cookie,
				Path:     "/",
				MaxAge:   int(sessionMax / time.Second),
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			http.Redirect(w, r, "/#key="+key, http.StatusSeeOther)
			return
		}
		// An old link in a signed-in browser: its page still has the key.
		if s.auth.hasCookie(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if status == http.StatusTooManyRequests {
		w.Write([]byte("Too many failed attempts. Wait a minute and try again.\n"))
		return
	}
	w.Write([]byte("This login link has expired or was already used. Open Stowaway again: from its icon next to the clock, or with \"stowaway ui\".\n"))
}

func (s *Server) recoverPanic(w http.ResponseWriter, r *http.Request) {
	v := recover()
	if v == nil {
		return
	}
	if v == http.ErrAbortHandler {
		panic(v)
	}
	s.logf("server: panic in %s %q: %s\n%s", r.Method, r.URL.Path, scrub(toString(v)), debug.Stack())
	writeError(w, http.StatusInternalServerError, "internal", "Something went wrong inside Stowaway.")
}
