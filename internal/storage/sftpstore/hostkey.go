package sftpstore

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// UnknownHostKeyError is returned by Open when the server's key is neither
// configured nor in known_hosts. A UI can show Fingerprint and, if the user
// accepts it, save it as the host_key setting.
type UnknownHostKeyError struct {
	Host        string
	Fingerprint string // "SHA256:..."
}

func (e *UnknownHostKeyError) Error() string {
	return fmt.Sprintf("sftp: the host key of %s is not known yet (fingerprint %s); check it with your provider and set it as host_key", e.Host, e.Fingerprint)
}

// HostKeyMismatchError means the server presented a different key from the one
// that was trusted.
type HostKeyMismatchError struct {
	Host string
	Got  string // fingerprint the server presented
	Want string // trusted fingerprint or fingerprints
}

func (e *HostKeyMismatchError) Error() string {
	return fmt.Sprintf("sftp: WARNING: THE HOST KEY OF %s DOES NOT MATCH THE TRUSTED ONE. "+
		"Someone may be intercepting the connection, or the server was reinstalled. "+
		"Nothing was sent. Expected %s, got %s. Do not change host_key until you have confirmed the new fingerprint with your provider.",
		e.Host, e.Want, e.Got)
}

// Plain key algorithms, one group per key family, in order of preference.
var keyFamilies = [][]string{
	{ssh.KeyAlgoED25519},
	{ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521},
	{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256},
}

func defaultAlgorithms() []string {
	return slices.Concat([]string{
		ssh.CertAlgoED25519v01, ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01,
		ssh.CertAlgoECDSA521v01, ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01,
	}, slices.Concat(keyFamilies...))
}

func algorithmsFor(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return keyFamilies[2]
	}
	return []string{keyType}
}

// verifier decides whether a server key is trusted.
type verifier struct {
	host   string // for messages
	pinFP  string
	pinKey ssh.PublicKey
	known  ssh.HostKeyCallback // nil if there is no known_hosts file
}

func newVerifier(host, hostKey, knownHostsFile string) (*verifier, error) {
	v := &verifier{host: host}
	hostKey = strings.TrimSpace(hostKey)
	switch {
	case strings.HasPrefix(hostKey, "SHA256:"):
		v.pinFP = strings.TrimRight(hostKey, "=")
		return v, nil
	case hostKey != "":
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKey))
		if err != nil {
			return nil, errors.New("sftp: host_key must be a SHA256:... fingerprint or a public key line such as \"ssh-ed25519 AAAA...\"")
		}
		v.pinKey = key
		return v, nil
	}
	optional := knownHostsFile == ""
	if optional {
		home, err := os.UserHomeDir()
		if err != nil {
			return v, nil
		}
		knownHostsFile = filepath.Join(home, ".ssh", "known_hosts")
	}
	cb, err := knownhosts.New(knownHostsFile)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return v, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sftp: reading known_hosts (or set host_key instead): %w", err)
	}
	v.known = cb
	return v, nil
}

func (v *verifier) check(addr string, remote net.Addr, key ssh.PublicKey) error {
	got := ssh.FingerprintSHA256(key)
	switch {
	case v.pinFP != "":
		if got == v.pinFP {
			return nil
		}
		return &HostKeyMismatchError{v.host, got, v.pinFP}
	case v.pinKey != nil:
		if bytes.Equal(key.Marshal(), v.pinKey.Marshal()) {
			return nil
		}
		return &HostKeyMismatchError{v.host, got, ssh.FingerprintSHA256(v.pinKey)}
	case v.known != nil:
		err := v.known(addr, remote, key)
		var ke *knownhosts.KeyError
		var re *knownhosts.RevokedError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &ke) && len(ke.Want) > 0:
			return &HostKeyMismatchError{v.host, got, fingerprints(ke.Want)}
		case errors.As(err, &re):
			return &HostKeyMismatchError{v.host, got, "a key that is not revoked in known_hosts"}
		case !errors.As(err, &ke):
			return fmt.Errorf("sftp: checking the host key of %s: %w", v.host, err)
		}
	}
	return &UnknownHostKeyError{v.host, got}
}

func fingerprints(keys []knownhosts.KnownKey) string {
	var out []string
	for _, k := range keys {
		out = append(out, ssh.FingerprintSHA256(k.Key))
	}
	return strings.Join(out, " or ")
}

// algorithms picks the host key algorithms to offer, so that a server with
// several keys presents the one we can verify.
func (v *verifier) algorithms(addr string, remote net.Addr) []string {
	if v.pinKey != nil {
		return algorithmsFor(v.pinKey.Type())
	}
	if v.pinFP == "" && v.known != nil {
		// Asking about a random key makes knownhosts list the ones it has.
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err == nil {
			probe, err := ssh.NewPublicKey(pub)
			if err == nil {
				var ke *knownhosts.KeyError
				if errors.As(v.known(addr, remote, probe), &ke) && len(ke.Want) > 0 {
					var algos []string
					for _, k := range ke.Want {
						algos = append(algos, algorithmsFor(k.Key.Type())...)
					}
					return algos
				}
			}
		}
	}
	return defaultAlgorithms()
}
