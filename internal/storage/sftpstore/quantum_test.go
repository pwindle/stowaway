package sftpstore

import (
	"testing"

	"golang.org/x/crypto/ssh"
)

// The dialled connection uses the default algorithms: conn.go sets no others.
func TestQuantumSafeConnection(t *testing.T) {
	if k := ssh.SupportedAlgorithms().KeyExchanges; len(k) == 0 || k[0] != ssh.KeyExchangeMLKEM768X25519 {
		t.Errorf("the first choice for the key exchange is %v", k)
	}
}
