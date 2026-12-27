// Package crypto holds every cryptographic decision Stowaway makes.
//
// A repository has one random 256-bit master key. It never leaves the client
// unwrapped. HKDF-SHA256 derives independent subkeys from it for sealing blobs,
// sealing metadata, naming blobs, and seeding the chunker, so no key is ever
// used for two purposes.
//
// All sealing uses XChaCha20-Poly1305 with random 192-bit nonces, which are
// large enough never to repeat in practice. Every ciphertext is bound through
// associated data to what it is and to its name, so a malicious provider cannot
// pass one object off as another.
//
// All of this is symmetric, with 256-bit keys. A quantum computer breaks public
// key cryptography, of which there is none here, and at best halves the
// strength of the rest to that of 128 bits. Do not add RSA or elliptic curves
// to this package; TestOnlySymmetric watches over it.
//
// Blobs are named with HMAC-SHA256 under a secret key instead of a plain hash.
// A provider therefore cannot test whether you store a file it already knows.
package crypto

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"
)

// Overhead is the number of bytes sealing adds to a plaintext.
const Overhead = chacha20poly1305.NonceSizeX + chacha20poly1305.Overhead

// ErrAuth means a ciphertext was modified, truncated, or sealed under another key.
var ErrAuth = errors.New("data failed authentication: it is corrupt, was tampered with, or belongs to another repository")

// ID names a blob or a pack.
type ID [32]byte

func (id ID) String() string { return hex.EncodeToString(id[:]) }

// Short returns a prefix for display.
func (id ID) Short() string { return hex.EncodeToString(id[:4]) }

// IsZero reports whether id is unset.
func (id ID) IsZero() bool { return id == ID{} }

func (id ID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *ID) UnmarshalText(b []byte) error {
	p, err := ParseID(string(b))
	if err == nil {
		*id = p
	}
	return err
}

// ParseID reads a 64-digit hex ID.
func ParseID(s string) (ID, error) {
	var id ID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(id) {
		return id, fmt.Errorf("invalid ID %q", s)
	}
	copy(id[:], b)
	return id, nil
}

// MasterKey is the root secret of a repository.
type MasterKey [32]byte

// NewMasterKey returns a random master key.
func NewMasterKey() MasterKey {
	return NewMasterKeyWith(nil)
}

// NewMasterKeyWith also mixes in extra randomness. See mixed.
func NewMasterKeyWith(extra []byte) MasterKey {
	return MasterKey(mixed(32, extra, "master-key"))
}

// mixed returns n random bytes. They come from the system, and extra, such as
// how somebody moved the mouse, is mixed in. Whoever wants to guess the result
// has to know both, so extra can make it stronger and never weaker, even if
// somebody else chose it.
func mixed(n int, extra []byte, what string) []byte {
	b := make([]byte, max(n, 64))
	rand.Read(b) // never fails: crypto/rand aborts the program instead
	if len(extra) == 0 {
		return b[:n]
	}
	out, err := hkdf.Key(sha256.New, append(b, extra...), nil, "stowaway/v1/mixed/"+what, n)
	if err != nil {
		panic(err) // only if n is too large
	}
	return out
}

// RandomHex returns n random bytes in hex, for object names.
func RandomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Kind says what a blob holds. It is part of the blob's ID and associated data.
type Kind byte

const (
	Data Kind = 'd' // file content
	Tree Kind = 't' // directory listing
)

func (k Kind) Valid() bool { return k == Data || k == Tree }

// Keys are the subkeys of one repository. It is safe for concurrent use.
type Keys struct {
	blob, meta cipher.AEAD
	macs       sync.Pool // keyed HMAC-SHA256 states, reused to skip key setup
	gear       [32]byte
}

func subkey(m MasterKey, purpose string) []byte {
	k, err := hkdf.Expand(sha256.New, m[:], "stowaway/v1/"+purpose, 32)
	if err != nil {
		panic(err) // only possible for absurd output lengths
	}
	return k
}

func aead(key []byte) cipher.AEAD {
	a, err := chacha20poly1305.NewX(key)
	if err != nil {
		panic(err) // only possible for a wrong key length
	}
	return a
}

// Derive expands the master key into subkeys.
func (m MasterKey) Derive() *Keys {
	k := &Keys{blob: aead(subkey(m, "blob-seal")), meta: aead(subkey(m, "meta-seal"))}
	idKey := subkey(m, "blob-id")
	k.macs.New = func() any { return hmac.New(sha256.New, idKey) }
	copy(k.gear[:], subkey(m, "chunker"))
	return k
}

// ChunkerSeed returns the secret that shapes chunk boundaries, so that the
// sizes of chunks do not fingerprint known files.
func (k *Keys) ChunkerSeed() [32]byte { return k.gear }

// BlobID names a plaintext. Equal contents of equal kind get equal IDs, which
// is what makes deduplication work.
func (k *Keys) BlobID(kind Kind, plaintext []byte) (id ID) {
	h := k.macs.Get().(hash.Hash)
	h.Reset()
	h.Write([]byte{byte(kind)})
	h.Write(plaintext)
	h.Sum(id[:0])
	k.macs.Put(h)
	return id
}

// Equal compares IDs in constant time.
func (id ID) Equal(o ID) bool { return subtle.ConstantTimeCompare(id[:], o[:]) == 1 }

func seal(a cipher.AEAD, dst, plaintext, ad []byte) []byte {
	var nonce [chacha20poly1305.NonceSizeX]byte
	rand.Read(nonce[:])
	dst = append(dst, nonce[:]...)
	return a.Seal(dst, nonce[:], plaintext, ad)
}

func open(a cipher.AEAD, ciphertext, ad []byte) ([]byte, error) {
	if len(ciphertext) < Overhead {
		return nil, ErrAuth
	}
	n := chacha20poly1305.NonceSizeX
	out, err := a.Open(nil, ciphertext[:n], ciphertext[n:], ad)
	if err != nil {
		return nil, ErrAuth
	}
	return out, nil
}

func blobAD(kind Kind, id ID) []byte {
	ad := make([]byte, 0, 64)
	ad = append(ad, "blob\x00"...)
	ad = append(ad, byte(kind))
	return append(ad, id[:]...)
}

// SealBlob appends the sealed blob to dst.
func (k *Keys) SealBlob(dst []byte, kind Kind, id ID, payload []byte) []byte {
	return seal(k.blob, dst, payload, blobAD(kind, id))
}

// OpenBlob reverses SealBlob. Success proves that the payload was sealed by a
// holder of the master key under exactly this kind and ID.
func (k *Keys) OpenBlob(kind Kind, id ID, ciphertext []byte) ([]byte, error) {
	return open(k.blob, ciphertext, blobAD(kind, id))
}

func metaAD(purpose, name string) []byte {
	return []byte("meta\x00" + purpose + "\x00" + name)
}

// SealMeta seals a metadata object (index, snapshot, lock, ...). purpose is
// what it is and name is the object's own name in storage.
func (k *Keys) SealMeta(purpose, name string, plaintext []byte) []byte {
	return seal(k.meta, nil, plaintext, metaAD(purpose, name))
}

// OpenMeta reverses SealMeta.
func (k *Keys) OpenMeta(purpose, name string, ciphertext []byte) ([]byte, error) {
	return open(k.meta, ciphertext, metaAD(purpose, name))
}
