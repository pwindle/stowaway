// Package update finds, checks and installs new versions of Stowaway.
//
// A release is described by one small signed file, the feed. It names the files
// of each system with their sizes and SHA-256 hashes. Whoever controls the
// server, or the connection to it, can therefore withhold a new version, but
// not make one up. Both signatures have to be right: Ed25519, and ML-DSA-65,
// which quantum computers cannot forge either.
package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The address of the feed and the public key that signs it. Both files are empty
// until somebody publishes Stowaway, and then this copy does not look for
// updates. The variables let a build use others.
var (
	//go:embed feed.txt
	defaultFeed string
	//go:embed key.pub
	defaultKey string

	Feed, Key string
)

const (
	signContext = "stowaway release v1"
	maxFeed     = 256 << 10
	maxFile     = 200 << 20
	feedTimeout = 30 * time.Second
)

// Names of the files that make up an installed copy.
const (
	Program  = "stowaway.exe"
	Launcher = "stowaway-open.exe"
)

// File is one file of a release.
type File struct {
	Name   string `json:"name"` // what it is called once installed
	URL    string `json:"url"`  // may be relative to the feed
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Release is what the feed says about the newest version.
type Release struct {
	Version string            `json:"version"`
	Date    time.Time         `json:"date"`
	Notes   string            `json:"notes,omitempty"`
	Files   map[string][]File `json:"files"` // by system, such as "windows/amd64"
}

type envelope struct {
	Release []byte `json:"release"` // the exact bytes that are signed
	Ed25519 []byte `json:"ed25519"`
	MLDSA65 []byte `json:"mldsa65"`
}

// SigningKey signs releases. It is only used where they are made.
type SigningKey struct {
	ed ed25519.PrivateKey
	ml *mldsa.PrivateKey
}

// SeedSize is the size of the secret a SigningKey is made from.
const SeedSize = ed25519.SeedSize + mldsa.PrivateKeySize

// NewSigningKey makes the key of a secret of SeedSize random bytes.
func NewSigningKey(seed []byte) (*SigningKey, error) {
	if len(seed) != SeedSize {
		return nil, errors.New("the signing key has the wrong size")
	}
	ml, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[ed25519.SeedSize:])
	if err != nil {
		return nil, err
	}
	return &SigningKey{ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize]), ml}, nil
}

// Public is the text of the matching public key.
func (k *SigningKey) Public() string {
	return base64.StdEncoding.EncodeToString(append(slices.Clone(k.ed.Public().(ed25519.PublicKey)), k.ml.PublicKey().Bytes()...))
}

// Sign returns the feed for r.
func (k *SigningKey) Sign(r Release) ([]byte, error) {
	if _, ok := parseVersion(r.Version); !ok {
		return nil, fmt.Errorf("%q is not a version such as 1.2.3", r.Version)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	e := envelope{Release: b}
	if e.Ed25519, err = k.ed.Sign(nil, b, &ed25519.Options{Context: signContext}); err != nil {
		return nil, err
	}
	if e.MLDSA65, err = k.ml.Sign(nil, b, &mldsa.Options{Context: signContext}); err != nil {
		return nil, err
	}
	return json.Marshal(e)
}

// Open checks the signatures of a feed and returns what it says.
func Open(feed []byte, key string) (*Release, error) {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil || len(pub) != ed25519.PublicKeySize+mldsa.MLDSA65PublicKeySize {
		return nil, errors.New("this copy has no usable key to check updates with")
	}
	ml, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pub[ed25519.PublicKeySize:])
	if err != nil {
		return nil, err
	}
	var e envelope
	if err := json.Unmarshal(feed, &e); err != nil {
		return nil, errors.New("the answer is not a list of updates")
	}
	if ed25519.VerifyWithOptions(pub[:ed25519.PublicKeySize], e.Release, e.Ed25519, &ed25519.Options{Context: signContext}) != nil ||
		mldsa.Verify(ml, e.Release, e.MLDSA65, &mldsa.Options{Context: signContext}) != nil {
		return nil, errors.New("the signature of the update is wrong, so it was ignored")
	}
	var r Release
	if err := json.Unmarshal(e.Release, &r); err != nil {
		return nil, err
	}
	if _, ok := parseVersion(r.Version); !ok {
		return nil, fmt.Errorf("the update has no proper version: %q", r.Version)
	}
	return &r, nil
}

var versionRE = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})\.(\d{1,6})$`)

func parseVersion(s string) (v [3]int, ok bool) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

// Newer reports whether version a comes after b. An older version is never
// installed, or else somebody could bring back a fault that was repaired.
func Newer(a, b string) bool {
	x, okx := parseVersion(a)
	y, oky := parseVersion(b)
	return okx && oky && slices.Compare(x[:], y[:]) > 0
}

// Source is where updates come from.
type Source struct{ feed, key string }

// DefaultSource is what this copy was built with. ok is false if that is nothing.
func DefaultSource() (s Source, ok bool) {
	s = Source{strings.TrimSpace(Feed), strings.TrimSpace(Key)}
	if s.feed == "" && s.key == "" {
		s = Source{strings.TrimSpace(defaultFeed), strings.TrimSpace(defaultKey)}
	}
	return s, s.feed != "" && s.key != ""
}

// secure refuses addresses that others on the way could read or change. The
// signatures protect the contents anyway.
func secure(u *url.URL) error {
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "https" || u.Scheme == "http" && ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("updates are only loaded over https, not from %s://%s", u.Scheme, u.Host)
}

func get(ctx context.Context, address string) (*http.Response, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	if err := secure(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "stowaway") // no version, nothing about this computer
	client := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return secure(r.URL)
	}}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("the update server answered %s", res.Status)
	}
	return res, nil
}

// Latest reads the feed.
func (s Source) Latest(ctx context.Context) (*Release, error) {
	ctx, cancel := context.WithTimeout(ctx, feedTimeout)
	defer cancel()
	res, err := get(ctx, s.feed)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxFeed))
	if err != nil {
		return nil, err
	}
	return Open(b, s.key)
}

// CanInstall reports whether the copy at exe can replace itself: it was put
// there by the Windows installer, which comes with a launcher. Elsewhere the
// package manager or the user does it.
func CanInstall(exe string) bool {
	if runtime.GOOS != "windows" || !strings.EqualFold(filepath.Base(exe), Program) {
		return false
	}
	_, err := os.Stat(filepath.Join(filepath.Dir(exe), Launcher))
	return err == nil
}

// Download stores the files of r for this system next to those they replace,
// as Swap expects them. Each is checked before it gets there.
func (s Source) Download(ctx context.Context, r *Release, dir string) (names []string, err error) {
	files := r.Files[runtime.GOOS+"/"+runtime.GOARCH]
	if !slices.ContainsFunc(files, func(f File) bool { return f.Name == Program }) {
		return nil, fmt.Errorf("version %s is not available for this system", r.Version)
	}
	base, err := url.Parse(s.feed)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.Name != Program && f.Name != Launcher {
			return nil, fmt.Errorf("the update contains an unexpected file: %q", f.Name)
		}
		u, err := base.Parse(f.URL)
		if err != nil {
			return nil, err
		}
		if err := download(ctx, u.String(), f, filepath.Join(dir, stagedName(f.Name))); err != nil {
			return nil, fmt.Errorf("downloading version %s: %w", r.Version, err)
		}
		names = append(names, f.Name)
	}
	return names, nil
}

func download(ctx context.Context, address string, f File, to string) error {
	if f.Size <= 0 || f.Size > maxFile {
		return errors.New("a file has an impossible size")
	}
	want, err := hex.DecodeString(f.SHA256)
	if err != nil || len(want) != sha256.Size {
		return errors.New("a file has no proper hash")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	res, err := get(ctx, address)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, f.Size+1))
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(b); int64(len(b)) != f.Size || !bytes.Equal(sum[:], want) {
		return errors.New("a file is damaged or not the one that was signed")
	}
	return Stage(to, b)
}
