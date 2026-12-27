package webdavstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"stowaway/internal/storage"
)

// stallTimeout aborts a request that makes no progress for this long, so that
// a dead link cannot hang a transfer forever.
var stallTimeout = 5 * time.Minute

const maxRedirects = 5

func newClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// Compression would hide the true length of what we download.
	t.DisableCompression = true
	t.MaxIdleConnsPerHost = 16
	return &http.Client{
		Transport: t,
		// Redirects are followed by hand: net/http turns a redirected PUT into
		// a GET, which would look like a successful upload.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// watched restarts the stall timer whenever data moves.
type watched struct {
	io.Reader
	timer *time.Timer
}

func (w watched) Read(p []byte) (int, error) {
	n, err := w.Reader.Read(p)
	if n > 0 {
		w.timer.Reset(stallTimeout)
	}
	return n, err
}

type responseBody struct {
	watched
	close func() error
}

func (b responseBody) Close() error { return b.close() }

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host)
}

// upgrade reports whether b is the https form of the http address a.
func upgrade(a, b *url.URL) bool {
	return a.Scheme == "http" && b.Scheme == "https" && strings.EqualFold(a.Hostname(), b.Hostname())
}

// do sends one request. Credentials only ever go to the configured server.
func (s *store) do(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte) (*http.Response, error) {
	for range maxRedirects + 1 {
		res, err := s.send(ctx, method, u, header, body)
		if err != nil {
			return nil, err
		}
		switch res.StatusCode {
		case 301, 302, 303, 307, 308:
		default:
			return res, nil
		}
		loc, err := res.Location()
		drain(res)
		if err != nil {
			return nil, fmt.Errorf("webdav: %s: redirect without a usable address", method)
		}
		trusted := sameOrigin(s.base, loc) || upgrade(s.base, loc)
		// A download may be served elsewhere, without our credentials.
		elsewhere := method == http.MethodGet && loc.Scheme == "https"
		if !trusted && !elsewhere {
			return nil, storage.Permanent(fmt.Errorf("webdav: server redirects to another address (%s://%s); not sending credentials there, check the URL", loc.Scheme, loc.Host))
		}
		loc.User = nil
		u = loc
	}
	return nil, errors.New("webdav: too many redirects")
}

func (s *store) send(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte) (*http.Response, error) {
	cctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(stallTimeout, cancel)
	stop := func() {
		timer.Stop()
		cancel()
	}
	var rd io.Reader
	if body != nil {
		rd = watched{bytes.NewReader(body), timer}
	}
	req, err := http.NewRequestWithContext(cctx, method, u.String(), rd)
	if err != nil {
		stop()
		return nil, storage.Permanent(fmt.Errorf("webdav: cannot build %s request", method))
	}
	if body != nil {
		req.ContentLength = int64(len(body))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(watched{bytes.NewReader(body), timer}), nil
		}
		if len(body) == 0 {
			req.Body = http.NoBody
		}
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if (s.user != "" || s.password != "") && (sameOrigin(s.base, u) || upgrade(s.base, u)) {
		req.SetBasicAuth(s.user, s.password)
	}
	res, err := s.client.Do(req)
	if err != nil {
		stalled := ctx.Err() == nil && cctx.Err() != nil
		stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stalled {
			return nil, fmt.Errorf("webdav: %s: no progress for %s", method, stallTimeout)
		}
		// url.Error repeats the address, which after a redirect may carry
		// access tokens.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		err = fmt.Errorf("webdav: %s %s: %w", method, u.Host, err)
		var cert *tls.CertificateVerificationError
		if errors.As(err, &cert) {
			err = storage.Permanent(err)
		}
		return nil, err
	}
	orig := res.Body
	res.Body = responseBody{watched{orig, timer}, func() error {
		defer stop()
		return orig.Close()
	}}
	return res, nil
}

// drain discards a response so that its connection can be reused.
func drain(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
}

// statusError describes an unexpected response. 404 is left to the caller.
func statusError(op, name string, code int) error {
	err := fmt.Errorf("webdav: %s %s: server answered %d %s", op, name, code, http.StatusText(code))
	switch code {
	case http.StatusUnauthorized:
		err = fmt.Errorf("%w (check the user name and password; many services need an app password)", err)
	case http.StatusInsufficientStorage:
		err = fmt.Errorf("%w (the storage is full)", err)
	case http.StatusForbidden, http.StatusRequestEntityTooLarge:
	default:
		return err
	}
	return storage.Permanent(err)
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
