package app

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/zalando/go-keyring"

	"stowaway/internal/crypto"
)

const (
	keyringService = "stowaway"
	// chunkSize fits every platform: Windows Credential Manager takes 2560
	// bytes, the macOS keychain tool about 4096 including its encoding.
	chunkSize    = 2000
	chunkPrefix  = "stowaway-chunks:"
	secretsFile  = "secrets.json"
	deviceName   = "_device" // destination names cannot start with "_"
	deviceSecret = "secret"
)

var errNoSecret = errors.New("secret not found")

// keychain is the part of an OS keychain that is used.
type keychain interface {
	Set(user, value string) error
	Get(user string) (string, error) // errNoSecret if absent
	Delete(user string) error        // absent is not an error
}

type osKeychain struct{}

func (osKeychain) Set(user, value string) error { return keyring.Set(keyringService, user, value) }

func (osKeychain) Get(user string) (string, error) {
	v, err := keyring.Get(keyringService, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", errNoSecret
	}
	return v, err
}

func (osKeychain) Delete(user string) error {
	if err := keyring.Delete(keyringService, user); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}

// secretStore keeps secrets in the keychain, and in a private file where there
// is no keychain. Errors name the secret, never its value.
type secretStore struct {
	ring keychain // nil: file only
	path string
	mu   sync.Mutex
}

func newSecretStore(home string) *secretStore {
	s := &secretStore{path: filepath.Join(home, secretsFile)}
	if os.Getenv("STOWAWAY_SECRETS") != "file" {
		s.ring = osKeychain{}
	}
	return s
}

func secretUser(ref, destination, key string) string { return ref + "/" + destination + "/" + key }

// usable reports whether the keychain answers at all.
func (s *secretStore) usable() bool {
	if s.ring == nil {
		return false
	}
	_, err := s.ring.Get("probe")
	return err == nil || errors.Is(err, errNoSecret)
}

func (s *secretStore) Set(user, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usable() {
		if err := s.ringSet(user, value); err != nil {
			return fmt.Errorf("storing %q in the system keychain: %w", user, err)
		}
		return s.fileEdit(func(m map[string]string) { delete(m, user) })
	}
	return s.fileEdit(func(m map[string]string) { m[user] = value })
}

func (s *secretStore) Get(user string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ringErr error
	if s.ring != nil {
		v, err := s.ringGet(user)
		if err == nil {
			return v, nil
		}
		if !errors.Is(err, errNoSecret) {
			ringErr = err
		}
	}
	m, err := s.fileRead()
	if err != nil {
		return "", err
	}
	if v, ok := m[user]; ok {
		return v, nil
	}
	if ringErr != nil {
		return "", fmt.Errorf("reading %q from the system keychain: %w", user, ringErr)
	}
	return "", fmt.Errorf("%w: %q", errNoSecret, user)
}

func (s *secretStore) Delete(user string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ringErr error
	if s.usable() {
		ringErr = s.ringDelete(user)
	}
	return errors.Join(ringErr, s.fileEdit(func(m map[string]string) { delete(m, user) }))
}

// plain reports whether any secret under ref is kept in the file.
func (s *secretStore) plain(ref string) bool {
	m, err := s.fileRead()
	if err != nil {
		return false
	}
	for k := range m {
		if strings.HasPrefix(k, ref+"/") {
			return true
		}
	}
	return false
}

func (s *secretStore) fileRead() (map[string]string, error) {
	m := map[string]string{}
	if err := readJSON(s.path, &m); err != nil {
		return nil, fmt.Errorf("%s cannot be read", s.path) // the cause could quote a secret
	}
	return m, nil
}

func (s *secretStore) fileEdit(edit func(map[string]string)) error {
	m, err := s.fileRead()
	if err != nil {
		return err
	}
	before := fmt.Sprint(m)
	edit(m)
	if before == fmt.Sprint(m) {
		return nil
	}
	if len(m) == 0 {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeJSON(s.path, m)
}

// Long values are base64 encoded and split. Every write uses new chunk names
// and switches the head last, so the old value stays whole until then.

type chunkHead struct {
	gen string
	n   int
	sum string
}

func parseHead(v string) (chunkHead, bool) {
	rest, ok := strings.CutPrefix(v, chunkPrefix)
	if !ok {
		return chunkHead{}, false
	}
	f := strings.Split(rest, ":")
	if len(f) != 3 {
		return chunkHead{}, false
	}
	n, err := strconv.Atoi(f[1])
	if err != nil || n < 1 || n > 1000 {
		return chunkHead{}, false
	}
	return chunkHead{f[0], n, f[2]}, true
}

func (h chunkHead) name(user string, i int) string { return fmt.Sprintf("%s#%s.%d", user, h.gen, i) }

func checksum(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:8])
}

func (s *secretStore) ringSet(user, value string) error {
	old, oldErr := s.ring.Get(user)
	if len(value) <= chunkSize && !strings.HasPrefix(value, chunkPrefix) {
		if err := s.ring.Set(user, value); err != nil {
			return err
		}
	} else {
		enc := base64.StdEncoding.EncodeToString([]byte(value))
		h := chunkHead{gen: crypto.RandomHex(4), n: (len(enc) + chunkSize - 1) / chunkSize, sum: checksum(value)}
		for i := range h.n {
			if err := s.ring.Set(h.name(user, i), enc[i*chunkSize:min((i+1)*chunkSize, len(enc))]); err != nil {
				s.dropChunks(user, h)
				return err
			}
		}
		if err := s.ring.Set(user, fmt.Sprintf("%s%s:%d:%s", chunkPrefix, h.gen, h.n, h.sum)); err != nil {
			s.dropChunks(user, h)
			return err
		}
	}
	if oldErr == nil {
		if h, ok := parseHead(old); ok {
			s.dropChunks(user, h)
		}
	}
	return nil
}

func (s *secretStore) ringGet(user string) (string, error) {
	v, err := s.ring.Get(user)
	if err != nil {
		return "", err
	}
	h, ok := parseHead(v)
	if !ok {
		return v, nil
	}
	var enc strings.Builder
	for i := range h.n {
		c, err := s.ring.Get(h.name(user, i))
		if err != nil {
			return "", fmt.Errorf("part %d is missing from the keychain", i+1)
		}
		enc.WriteString(c)
	}
	raw, err := base64.StdEncoding.DecodeString(enc.String())
	if err != nil || checksum(string(raw)) != h.sum {
		return "", errors.New("the stored parts do not fit together")
	}
	return string(raw), nil
}

func (s *secretStore) ringDelete(user string) error {
	v, err := s.ring.Get(user)
	if errors.Is(err, errNoSecret) {
		return nil
	}
	if err != nil {
		return err
	}
	if h, ok := parseHead(v); ok {
		s.dropChunks(user, h)
	}
	return s.ring.Delete(user)
}

func (s *secretStore) dropChunks(user string, h chunkHead) {
	for i := range h.n {
		s.ring.Delete(h.name(user, i))
	}
}
