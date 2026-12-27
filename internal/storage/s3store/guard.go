package s3store

// Protection against what the S3 client takes at face value: connections that
// stop moving, and answers that did not come from an S3 service.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// netStall is how long a connection may move no bytes at all, in either
// direction, before it is cut. It covers what the other timeouts do not: the
// bodies of listings and of error and status answers. Tests shorten it.
var netStall = defaultStall + 30*time.Second

type idleConn struct {
	net.Conn
	limit time.Duration
}

func (c idleConn) Read(p []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(c.limit))
	return c.Conn.Read(p)
}

func (c idleConn) Write(p []byte) (int, error) {
	// Both: a read waiting for the answer to this upload must not expire while
	// the upload is still going.
	c.Conn.SetDeadline(time.Now().Add(c.limit))
	return c.Conn.Write(p)
}

func idleDialer(d *net.Dialer, limit time.Duration) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return idleConn{c, limit}, nil
	}
}

// checked rejects answers that the client would misread. Errors it returns are
// retryable.
type checked struct{ next http.RoundTripper }

type peeked struct {
	*bufio.Reader
	io.Closer
}

func (c checked) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.next.RoundTrip(r)
	if err != nil || r.Method == http.MethodHead {
		return res, err
	}
	reject := func(why string) (*http.Response, error) {
		res.Body.Close()
		return nil, errors.New(why)
	}
	root := ""
	if q := r.URL.Query(); r.Method == http.MethodGet && res.StatusCode == http.StatusOK && q.Has("prefix") {
		root = "ListBucketResult"
		if q.Has("versions") {
			root = "ListVersionsResult"
		}
	}
	// The client turns any 404 it cannot read into "no such key".
	missing := res.StatusCode == http.StatusNotFound
	if root != "" || missing {
		br := bufio.NewReaderSize(res.Body, 4096)
		res.Body = peeked{br, res.Body}
		head, err := br.Peek(1024)
		if err != nil && err != io.EOF {
			res.Body.Close()
			return nil, err
		}
		if missing && !bytes.Contains(head, []byte("<Code>")) {
			return reject("the server answered 404 without saying what is missing; is this an S3 endpoint?")
		}
		if root != "" && !bytes.Contains(head, []byte(root)) {
			return reject("the server answered a listing request with something that is not a listing")
		}
	}
	if r.Method == http.MethodDelete && res.StatusCode == http.StatusOK &&
		strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		return reject("the server answered a deletion with a web page")
	}
	return res, nil
}
