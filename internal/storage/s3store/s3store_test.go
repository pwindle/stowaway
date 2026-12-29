package s3store

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"stowaway/internal/storage"
	"stowaway/internal/storage/storagetest"
)

const (
	testAccess = "AKIDTESTACCESSKEY"
	testSecret = "sEcReT/test+key0123456789abcdefgh"
	testRegion = "eu-test-1"
	testHost   = "s3.fake.test" // virtual-host style: <bucket>.s3.fake.test
	pageSize   = 3
)

type object struct {
	data  []byte
	class string
}

// fake is a small S3 server. It checks SigV4 signatures on its own, from the
// specification, and can be told to misbehave.
type fake struct {
	mu      sync.Mutex
	buckets map[string]map[string]object
	log     []string // "METHOD bucket key?query"
	srv     *httptest.Server
	quit    chan struct{}

	// Faults. A positive counter affects that many requests; -1 affects all.
	truncate    int // GET: send half the body, then drop the connection
	stall       int // GET: send half the body, then hang
	ignoreRange int // GET: answer 200 with the whole object
	fail503     int
	corrupt     int // PUT: damage the body in transit
	failPage    int // LIST: fail requests that carry a continuation token
	v1Only      bool
	deny        *s3Err // answer every request with this

	versioning   string               // "Enabled": keep old versions, keyed "bucket/key"
	history      map[string][]version // oldest first
	versionID    int
	noVersioning *s3Err // answer for GET ?versioning
	noVersions   *s3Err // answer for listing versions
	noPurge      *s3Err // answer for DELETE of one version

	// raw, if set and returning true, has answered the request.
	raw func(w http.ResponseWriter, r *http.Request) bool
}

type s3Err struct {
	status        int
	code, message string
}

func newFake(t *testing.T) *fake {
	f := &fake{buckets: map[string]map[string]object{}, quit: make(chan struct{})}
	f.srv = httptest.NewServer(f)
	t.Cleanup(func() { close(f.quit); f.srv.Close() })
	return f
}

type version struct {
	id     string
	marker bool
	data   []byte
}

// record appends a version, or a delete marker, when the bucket is versioned.
func (f *fake) record(bucket, key string, data []byte, marker bool) {
	if f.versioning == "" {
		return
	}
	if f.history == nil {
		f.history = map[string][]version{}
	}
	f.versionID++
	f.history[bucket+"/"+key] = append(f.history[bucket+"/"+key], version{fmt.Sprintf("v%d", f.versionID), marker, data})
}

func (f *fake) listVersions(w http.ResponseWriter, bucket string, q url.Values) {
	type row struct {
		key    string
		latest bool
		v      version
	}
	var rows []row
	for full, vs := range f.history {
		key, ok := strings.CutPrefix(full, bucket+"/")
		if !ok || !strings.HasPrefix(key, q.Get("prefix")) {
			continue
		}
		for i := len(vs) - 1; i >= 0; i-- {
			rows = append(rows, row{key, i == len(vs)-1, vs[i]})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
	if m := q.Get("key-marker"); m != "" {
		for i, r := range rows {
			if r.key == m && r.v.id == q.Get("version-id-marker") {
				rows = rows[i+1:]
				break
			}
		}
	}
	truncated := len(rows) > pageSize
	if truncated {
		rows = rows[:pageSize]
	}
	fmt.Fprintf(w, "<ListVersionsResult><IsTruncated>%v</IsTruncated>", truncated)
	for _, r := range rows {
		tag := "Version"
		if r.v.marker {
			tag = "DeleteMarker"
		}
		fmt.Fprintf(w, "<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%v</IsLatest><Size>%d</Size><LastModified>2026-01-02T03:04:05.000Z</LastModified></%s>",
			tag, r.key, r.v.id, r.latest, len(r.v.data), tag)
	}
	if truncated {
		last := rows[len(rows)-1]
		fmt.Fprintf(w, "<NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker>", last.key, last.v.id)
	}
	fmt.Fprint(w, "</ListVersionsResult>")
}

func (f *fake) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func use(n *int) bool {
	if *n == 0 {
		return false
	}
	if *n > 0 {
		*n--
	}
	return true
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>", code)
	xml.EscapeText(w, []byte(message))
	fmt.Fprint(w, "</Message></Error>")
}

// encode is the URI encoding of the SigV4 specification.
func encode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' || (c == '/' && keepSlash) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func mac(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func verifySignature(r *http.Request) *s3Err {
	rest, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !ok {
		return &s3Err{403, "AccessDenied", "not signed with SigV4"}
	}
	parts := map[string]string{}
	for _, p := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		parts[k] = v
	}
	cred := strings.Split(parts["Credential"], "/")
	if len(cred) != 5 || cred[3] != "s3" || cred[4] != "aws4_request" {
		return &s3Err{400, "AuthorizationHeaderMalformed", "bad credential scope"}
	}
	if cred[0] != testAccess {
		return &s3Err{403, "InvalidAccessKeyId", "no such key " + cred[0]}
	}
	date := r.Header.Get("X-Amz-Date")
	if !strings.HasPrefix(date, cred[1]) {
		return &s3Err{403, "AccessDenied", "date mismatch"}
	}

	var query []string
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			query = append(query, encode(k, false)+"="+encode(v, false))
		}
	}
	sort.Strings(query)

	signed := strings.Split(parts["SignedHeaders"], ";")
	if !slices.Contains(signed, "host") || !slices.Contains(signed, "x-amz-content-sha256") {
		return &s3Err{403, "AccessDenied", "required headers are not signed"}
	}
	for name := range r.Header {
		if n := strings.ToLower(name); strings.HasPrefix(n, "x-amz-") && !slices.Contains(signed, n) {
			return &s3Err{403, "AccessDenied", "unsigned header " + n}
		}
	}
	var headers strings.Builder
	for _, name := range signed {
		var v string
		switch name {
		case "host":
			v = r.Host
		case "content-length":
			v = strconv.FormatInt(r.ContentLength, 10)
		default:
			v = strings.Join(r.Header.Values(name), ",")
		}
		fmt.Fprintf(&headers, "%s:%s\n", name, strings.Join(strings.Fields(v), " "))
	}

	canonical := strings.Join([]string{
		r.Method,
		encode(r.URL.Path, true),
		strings.Join(query, "&"),
		headers.String(),
		parts["SignedHeaders"],
		r.Header.Get("X-Amz-Content-Sha256"),
	}, "\n")
	scope := strings.Join(cred[1:], "/")
	toSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hexSHA([]byte(canonical))
	key := []byte("AWS4" + testSecret)
	for _, s := range cred[1:] {
		key = mac(key, s)
	}
	if hex.EncodeToString(mac(key, toSign)) != parts["Signature"] {
		// Echoes the key ID, as some providers do.
		return &s3Err{403, "SignatureDoesNotMatch", "signature mismatch for " + cred[0]}
	}
	return nil
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key := "", strings.TrimPrefix(r.URL.Path, "/")
	if host, _, _ := net.SplitHostPort(r.Host); strings.HasSuffix(host, "."+testHost) {
		bucket = strings.TrimSuffix(host, "."+testHost)
	} else {
		bucket, key, _ = strings.Cut(key, "/")
	}
	data, readErr := io.ReadAll(r.Body)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, r.Method+" "+bucket+" "+key+"?"+r.URL.RawQuery)
	if readErr != nil {
		return
	}
	if f.raw != nil && f.raw(w, r) {
		return
	}
	if use(&f.fail503) {
		writeErr(w, 503, "SlowDown", "please slow down")
		return
	}
	if f.deny != nil {
		writeErr(w, f.deny.status, f.deny.code, f.deny.message)
		return
	}
	if e := verifySignature(r); e != nil {
		writeErr(w, e.status, e.code, e.message)
		return
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if r.Header.Get("X-Amz-Trailer") != "" || strings.HasPrefix(payload, "STREAMING") || r.Header.Get("Content-Encoding") != "" {
		writeErr(w, 501, "NotImplemented", "streaming and trailers are not supported")
		return
	}
	if r.Method == http.MethodPut && key != "" {
		if payload == "UNSIGNED-PAYLOAD" || r.Header.Get("Content-Md5") == "" {
			writeErr(w, 400, "InvalidRequest", "upload without integrity check")
			return
		}
		if len(data) > 0 && use(&f.corrupt) {
			data[len(data)/2] ^= 1
		}
		sum := md5.Sum(data)
		if base64.StdEncoding.EncodeToString(sum[:]) != r.Header.Get("Content-Md5") {
			writeErr(w, 400, "BadDigest", "Content-MD5 does not match")
			return
		}
	}
	if payload != "UNSIGNED-PAYLOAD" && payload != hexSHA(data) {
		writeErr(w, 400, "XAmzContentSHA256Mismatch", "payload hash does not match")
		return
	}

	q := r.URL.Query()
	objects, exists := f.buckets[bucket]
	switch {
	case key == "" && q.Has("location"):
		if !exists {
			writeErr(w, 404, "NoSuchBucket", "no such bucket")
			return
		}
		fmt.Fprintf(w, "<LocationConstraint>%s</LocationConstraint>", testRegion)
	case key == "" && r.Method == http.MethodPut:
		if exists {
			writeErr(w, 409, "BucketAlreadyOwnedByYou", "yours already")
			return
		}
		f.buckets[bucket] = map[string]object{}
	case !exists:
		if r.Method == http.MethodHead {
			w.WriteHeader(404)
			return
		}
		writeErr(w, 404, "NoSuchBucket", "no such bucket")
	case key == "" && r.Method == http.MethodGet && q.Has("versioning"):
		if e := f.noVersioning; e != nil {
			writeErr(w, e.status, e.code, e.message)
			return
		}
		fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", f.versioning)
	case key == "" && r.Method == http.MethodGet && q.Has("versions"):
		if e := f.noVersions; e != nil {
			writeErr(w, e.status, e.code, e.message)
			return
		}
		f.listVersions(w, bucket, q)
	case key == "" && r.Method == http.MethodGet:
		f.list(w, q, objects)
	case r.Method == http.MethodPut:
		objects[key] = object{data, r.Header.Get("X-Amz-Storage-Class")}
		f.record(bucket, key, data, false)
	case r.Method == http.MethodDelete:
		if id := q.Get("versionId"); id != "" {
			if e := f.noPurge; e != nil {
				writeErr(w, e.status, e.code, e.message)
				return
			}
			vs := slices.DeleteFunc(f.history[bucket+"/"+key], func(v version) bool { return v.id == id })
			f.history[bucket+"/"+key] = vs
			delete(objects, key)
			if n := len(vs); n > 0 && !vs[n-1].marker {
				objects[key] = object{data: vs[n-1].data}
			}
		} else {
			delete(objects, key)
			f.record(bucket, key, nil, true)
		}
		w.WriteHeader(204)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		o, ok := objects[key]
		if !ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(404)
				return
			}
			writeErr(w, 404, "NoSuchKey", "no such key")
			return
		}
		f.get(w, r, o.data)
	default:
		writeErr(w, 405, "MethodNotAllowed", "no")
	}
}

// get is called with f.mu held.
func (f *fake) get(w http.ResponseWriter, r *http.Request, data []byte) {
	status, out := 200, data
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	if spec, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok && !use(&f.ignoreRange) {
		a, z, _ := strings.Cut(spec, "-")
		first, _ := strconv.Atoi(a)
		last := len(data) - 1
		if z != "" {
			n, _ := strconv.Atoi(z)
			last = min(n, last)
		}
		if first >= len(data) || first > last {
			writeErr(w, 416, "InvalidRange", "range not satisfiable")
			return
		}
		status, out = 206, data[first:last+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(data)))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	truncate := len(out) > 1 && use(&f.truncate)
	stall := !truncate && len(out) > 1 && use(&f.stall)
	if !truncate && !stall {
		w.Write(out)
		return
	}
	w.Write(out[:len(out)/2])
	w.(http.Flusher).Flush()
	if stall {
		f.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-f.quit:
		}
		f.mu.Lock()
	}
	panic(http.ErrAbortHandler)
}

func (f *fake) list(w http.ResponseWriter, q url.Values, objects map[string]object) {
	v2 := q.Get("list-type") == "2" && !f.v1Only
	after := q.Get("marker")
	if v2 {
		after = q.Get("continuation-token")
	}
	if after != "" && use(&f.failPage) {
		writeErr(w, 500, "InternalError", "page failed")
		return
	}
	var keys []string
	for k := range objects {
		if strings.HasPrefix(k, q.Get("prefix")) && k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	limit := pageSize
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil && n < limit {
		limit = n
	}
	truncated := len(keys) > limit
	if truncated {
		keys = keys[:limit]
	}
	fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%v</IsTruncated>", truncated)
	for _, k := range keys {
		fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-01-02T03:04:05.000Z</LastModified></Contents>",
			k, len(objects[k].data))
	}
	if truncated && v2 {
		fmt.Fprintf(w, "<NextContinuationToken>%s</NextContinuationToken>", keys[len(keys)-1])
	}
	fmt.Fprint(w, "</ListBucketResult>")
}

func (f *fake) config(extra map[string]string) storage.Config {
	cfg := storage.Config{
		Type:    "s3",
		Params:  map[string]string{"endpoint": f.srv.URL, "bucket": "vault"},
		Secrets: map[string]string{"access_key": testAccess, "secret_key": testSecret},
	}
	for k, v := range extra {
		cfg.Params[k] = v
	}
	return cfg
}

func (f *fake) open(t *testing.T, extra map[string]string) *backend {
	t.Helper()
	b, err := open(context.Background(), f.config(extra), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func fast(b storage.Backend) storage.Backend {
	return storage.WithRetry(b, storage.RetryOptions{Attempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond})
}

func noSecrets(t *testing.T, s string) {
	t.Helper()
	if strings.Contains(s, testSecret) || strings.Contains(s, testAccess) {
		t.Errorf("credentials leaked: %s", s)
	}
}

func wantPermanent(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, storage.ErrPermanent) || errors.Is(err, storage.ErrNotExist) {
		t.Fatalf("got %v, want a permanent error", err)
	}
	noSecrets(t, err.Error())
}

func wantRetryable(t *testing.T, err error) {
	t.Helper()
	if err == nil || errors.Is(err, storage.ErrPermanent) || errors.Is(err, storage.ErrNotExist) {
		t.Fatalf("got %v, want a retryable error", err)
	}
	noSecrets(t, err.Error())
}

func TestConformance(t *testing.T) {
	for _, style := range []string{"auto", "true", "false"} {
		for _, prefix := range []string{"", "/some/folder/"} {
			t.Run(fmt.Sprintf("path_style=%s,prefix=%q", style, prefix), func(t *testing.T) {
				f := newFake(t)
				// Neighbours that a prefixed backend must never see or touch.
				f.buckets["vault"] = map[string]object{}
				if prefix != "" {
					f.buckets["vault"]["outside"] = object{data: []byte("keep")}
					f.buckets["vault"]["some/folder-not/x"] = object{data: []byte("keep")}
				}
				extra := map[string]string{"path_style": style, "prefix": prefix}
				var tune func(*http.Transport)
				if style == "false" {
					_, port, _ := net.SplitHostPort(f.srv.Listener.Addr().String())
					extra["endpoint"] = "http://" + net.JoinHostPort(testHost, port)
					tune = func(tr *http.Transport) {
						tr.Proxy = nil
						tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
							return (&net.Dialer{}).DialContext(ctx, network, f.srv.Listener.Addr().String())
						}
					}
				}
				b, err := open(context.Background(), f.config(extra), tune)
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				storagetest.Run(t, b)
				f.set(func() {
					if prefix == "" {
						return
					}
					if len(f.buckets["vault"]) != 2 {
						t.Errorf("neighbours changed: %d objects in bucket", len(f.buckets["vault"]))
					}
					for _, line := range f.log {
						parts := strings.SplitN(line, " ", 3)
						key, query, _ := strings.Cut(parts[2], "?")
						if key != "" && !strings.HasPrefix(key, "some/folder/") {
							t.Errorf("request escaped the prefix: %s", line)
						}
						v, _ := url.ParseQuery(query)
						if v.Has("list-type") && !strings.HasPrefix(v.Get("prefix"), "some/folder/") {
							t.Errorf("listing escaped the prefix: %s", line)
						}
					}
				})
			})
		}
	}
}

func TestPaginationAndV1(t *testing.T) {
	f := newFake(t)
	b := f.open(t, nil)
	ctx := context.Background()
	for i := range 10 {
		if err := b.Put(ctx, fmt.Sprintf("data/%02d", i), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (n int, err error) {
		err = b.List(ctx, "data/", func(storage.Info) error { n++; return nil })
		return
	}
	for _, v1 := range []bool{false, true} {
		f.set(func() { f.v1Only = v1 })
		if n, err := count(); n != 10 || err != nil {
			t.Fatalf("v1=%v: %d objects, %v", v1, n, err)
		}
	}
	f.set(func() { f.v1Only, f.failPage = false, 1 })
	_, err := count()
	wantRetryable(t, err)
	f.set(func() { f.failPage = 1 })
	n := 0
	if err := fast(b).List(ctx, "data/", func(storage.Info) error { n++; return nil }); err != nil || n != 10 {
		t.Fatalf("retried listing: %d, %v", n, err)
	}
}

func TestBadResponses(t *testing.T) {
	f := newFake(t)
	b := f.open(t, nil)
	ctx := context.Background()
	data := bytes.Repeat([]byte("0123456789"), 100_000)
	if err := b.Put(ctx, "data/a", data); err != nil {
		t.Fatal(err)
	}
	ranges := [][2]int64{{0, -1}, {100, 5000}, {100, -1}}

	t.Run("truncated", func(t *testing.T) {
		for _, r := range ranges {
			f.set(func() { f.truncate = 1 })
			got, err := b.Get(ctx, "data/a", r[0], r[1])
			if got != nil {
				t.Fatalf("got %d bytes from a truncated answer", len(got))
			}
			wantRetryable(t, err)
		}
		f.set(func() { f.truncate = 2 })
		if got, err := fast(b).Get(ctx, "data/a", 0, -1); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("retry after truncation: %d bytes, %v", len(got), err)
		}
	})
	t.Run("stalled", func(t *testing.T) {
		b.stall = 100 * time.Millisecond
		defer func() { b.stall = defaultStall }()
		f.set(func() { f.stall = 1 })
		_, err := b.Get(ctx, "data/a", 0, -1)
		wantRetryable(t, err)
	})
	t.Run("ignored range", func(t *testing.T) {
		f.set(func() { f.ignoreRange = -1 })
		defer f.set(func() { f.ignoreRange = 0 })
		for _, r := range [][2]int64{{100, 5000}, {100, -1}, {0, 10}, {0, int64(len(data))}} {
			got, err := b.Get(ctx, "data/a", r[0], r[1])
			if got != nil {
				t.Fatalf("range %v: got %d bytes", r, len(got))
			}
			wantRetryable(t, err)
		}
		if got, err := b.Get(ctx, "data/a", 0, -1); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("unranged get: %v", err)
		}
		if info, err := b.Stat(ctx, "data/a"); err != nil || info.Size != int64(len(data)) {
			t.Fatalf("Stat: %+v, %v", info, err)
		}
		_, err := b.Get(ctx, "data/a", 10, int64(len(data)))
		wantPermanent(t, err)
	})
	t.Run("out of bounds is permanent", func(t *testing.T) {
		for _, r := range [][2]int64{{0, int64(len(data)) + 1}, {int64(len(data)), 1}, {int64(len(data)) + 1, -1}, {int64(len(data)) + 1, 0}, {-1, 1}} {
			_, err := b.Get(ctx, "data/a", r[0], r[1])
			wantPermanent(t, err)
		}
	})
	t.Run("503 then success", func(t *testing.T) {
		f.set(func() { f.fail503 = 1 })
		_, err := b.Get(ctx, "data/a", 0, 10)
		wantRetryable(t, err)
		r := fast(b)
		f.set(func() { f.fail503, f.log = 2, nil })
		if err := r.Put(ctx, "data/b", data); err != nil {
			t.Fatal(err)
		}
		f.set(func() {
			// Exactly three: the client itself must not retry.
			if len(f.log) != 3 {
				t.Errorf("%d requests for two failures and a success: %q", len(f.log), f.log)
			}
			f.fail503 = 2
		})
		if got, err := r.Get(ctx, "data/b", 0, -1); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("Get: %v", err)
		}
	})
	t.Run("corrupted upload", func(t *testing.T) {
		f.set(func() { f.corrupt = 1 })
		wantRetryable(t, b.Put(ctx, "data/c", data))
		if _, err := b.Stat(ctx, "data/c"); !errors.Is(err, storage.ErrNotExist) {
			t.Fatalf("a corrupted upload was stored: %v", err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		f.set(func() { f.stall = 1 })
		if _, err := b.Get(cctx, "data/a", 0, -1); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v", err)
		}
		if err := b.List(cctx, "", func(storage.Info) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("List: %v", err)
		}
	})
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	b := f.open(t, nil)
	ctx := context.Background()
	for _, c := range []struct {
		e    s3Err
		text string
	}{
		{s3Err{403, "RequestTimeTooSkewed", "skewed"}, "clock"},
		{s3Err{403, "AccessDenied", "Cannot upload files, storage cap exceeded."}, "cap"},
		{s3Err{403, "AccessDenied", "no, " + testAccess + " " + testSecret}, "Access denied"},
		{s3Err{404, "NoSuchBucket", "gone"}, "bucket does not exist"},
	} {
		f.set(func() { f.deny = &c.e })
		_, getErr := b.Get(ctx, "data/a", 0, -1)
		_, statErr := b.Stat(ctx, "data/a")
		for _, err := range []error{
			getErr, statErr,
			b.Put(ctx, "data/a", []byte("x")),
			b.Delete(ctx, "data/a"),
			b.List(ctx, "", func(storage.Info) error { return nil }),
		} {
			wantPermanent(t, err)
			if !strings.Contains(err.Error(), c.text) {
				t.Errorf("%s: unhelpful message: %v", c.e.code, err)
			}
		}
	}
}

func TestOpen(t *testing.T) {
	f := newFake(t)
	ctx := context.Background()

	_, err := open(ctx, f.config(map[string]string{"create_bucket": "false"}), nil)
	wantPermanent(t, err)
	if len(f.buckets) != 0 {
		t.Fatal("bucket created although create_bucket is false")
	}
	_, err = open(ctx, f.config(map[string]string{"create_bucket": "true", "expect_existing": "true"}), nil)
	wantPermanent(t, err)
	if len(f.buckets) != 0 {
		t.Fatal("bucket created while looking for an existing backup")
	}

	b, err := storage.Open(ctx, f.config(map[string]string{"prefix": "p"}))
	if err != nil {
		t.Fatal(err)
	}
	if want := "s3://vault/p (" + f.srv.URL + ")"; b.Location() != want {
		t.Errorf("Location = %q, want %q", b.Location(), want)
	}
	noSecrets(t, b.Location())

	for name, secret := range map[string]string{"secret_key": "wrong-secret-value", "access_key": "WRONGACCESSKEY"} {
		for _, region := range []string{"", testRegion} {
			cfg := f.config(map[string]string{"region": region})
			cfg.Secrets[name] = secret
			_, err := open(ctx, cfg, nil)
			wantPermanent(t, err)
			if strings.Contains(err.Error(), secret) {
				t.Errorf("leaked: %v", err)
			}
		}
	}

	for _, endpoint := range []string{"https://" + testAccess + ":" + testSecret + "@host", "ftp://host", "https://host/path"} {
		_, err := open(ctx, f.config(map[string]string{"endpoint": endpoint}), nil)
		wantPermanent(t, err)
	}

	// A bucket that vanishes later is not a missing object.
	f.set(func() { delete(f.buckets, "vault") })
	_, err = b.Get(ctx, "data/a", 0, -1)
	wantPermanent(t, err)
	_, err = b.Stat(ctx, "data/a")
	wantPermanent(t, err)

	// Nobody listening: retryable.
	cfg := f.config(map[string]string{"endpoint": "http://127.0.0.1:1"})
	_, err = open(ctx, cfg, nil)
	wantRetryable(t, err)
}

func TestStorageClass(t *testing.T) {
	f := newFake(t)
	b := f.open(t, map[string]string{"storage_class": "STANDARD_IA", "prefix": "data"})
	ctx := context.Background()
	for _, k := range []string{"data/x", "config"} {
		if err := b.Put(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.buckets["vault"]["data/data/x"].class; got != "STANDARD_IA" {
		t.Errorf("data class %q", got)
	}
	if got := f.buckets["vault"]["data/config"].class; got != "" {
		t.Errorf("config class %q", got)
	}
}

func TestEndpointAndRegion(t *testing.T) {
	if h, secure, err := parseEndpoint("s3.eu-central-003.backblazeb2.com/"); err != nil || !secure || h != "s3.eu-central-003.backblazeb2.com" {
		t.Error(h, secure, err)
	}
	for host, want := range map[string]string{
		"s3.eu-central-003.backblazeb2.com": "eu-central-003",
		"s3.eu-central-1.wasabisys.com:443": "eu-central-1",
		"s3.wasabisys.com":                  "us-east-1",
		"abc123.r2.cloudflarestorage.com":   "auto",
		"s3.fr-par.scw.cloud":               "fr-par",
		"fsn1.your-objectstorage.com":       "",
		"gateway.storjshare.io":             "",
	} {
		if got := regionFromHost(host); got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}

// TestRealService runs the suite against a real provider when configured. It
// works in a fresh folder of the bucket.
func TestRealService(t *testing.T) {
	env := func(k string) string { return os.Getenv("STOWAWAY_TEST_S3_" + k) }
	if env("ENDPOINT") == "" || env("BUCKET") == "" || env("ACCESS_KEY") == "" || env("SECRET_KEY") == "" {
		t.Skip("STOWAWAY_TEST_S3_* not set")
	}
	b, err := storage.Open(context.Background(), storage.Config{
		Type: "s3",
		Params: map[string]string{
			"endpoint": env("ENDPOINT"), "bucket": env("BUCKET"),
			"prefix": fmt.Sprintf("stowaway-test/%d", time.Now().UnixNano()),
		},
		Secrets: map[string]string{"access_key": env("ACCESS_KEY"), "secret_key": env("SECRET_KEY")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	storagetest.Run(t, fast(b))
}
