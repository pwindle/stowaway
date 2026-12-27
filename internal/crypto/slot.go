package crypto

import (
	"bytes"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

// Slot kinds.
const (
	SlotPassphrase = "passphrase" // typed by a person
	SlotRecovery   = "recovery"   // printed once, kept on paper
	SlotDevice     = "device"     // random, kept in this computer's keychain
)

// ErrWrongSecret means that no key slot opens with the given secret.
var ErrWrongSecret = errors.New("wrong passphrase or key")

// KDF describes how a secret is stretched into a key-wrapping key.
type KDF struct {
	Name      string `json:"name"` // "argon2id" or, for high-entropy secrets, "hkdf-sha256"
	Time      uint32 `json:"time,omitempty"`
	MemoryKiB uint32 `json:"memory_kib,omitempty"`
	Threads   uint8  `json:"threads,omitempty"`
}

// DefaultKDF costs about half a second and 256 MiB for every guess.
var DefaultKDF = KDF{Name: "argon2id", Time: 3, MemoryKiB: 256 << 10, Threads: 4}

// Slot is a wrapped copy of the master key. Slots are stored in the clear, so
// they reveal nothing except their kind and KDF settings. The label is sealed.
type Slot struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	KDF     KDF    `json:"kdf"`
	Salt    []byte `json:"salt"`
	Wrapped []byte `json:"wrapped"` // master key, sealed under the stretched secret
	Info    []byte `json:"info"`    // SlotInfo, sealed under the master key
}

// SlotInfo is the private description of a slot.
type SlotInfo struct {
	Label   string    `json:"label"`
	Created time.Time `json:"created"`
	Digest  []byte    `json:"digest"` // of the rest of the slot, to notice damage without the secret
}

// ErrSlotDamaged means that a slot is ours but no secret opens it any more.
var ErrSlotDamaged = errors.New("the key slot is damaged")

func (s *Slot) digest() []byte {
	d := sha256.Sum256(append(s.ad(), s.Wrapped...))
	return d[:]
}

func (s *Slot) ad() []byte {
	// Length-prefixed so that no two distinct slots share an encoding.
	var b []byte
	field := func(v []byte) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		b = append(b, v...)
	}
	field([]byte("stowaway/v1/slot"))
	field([]byte(s.ID))
	field([]byte(s.Kind))
	field([]byte(s.KDF.Name))
	b = binary.BigEndian.AppendUint32(b, uint32(s.Version))
	b = binary.BigEndian.AppendUint32(b, s.KDF.Time)
	b = binary.BigEndian.AppendUint32(b, s.KDF.MemoryKiB)
	b = append(b, s.KDF.Threads)
	field(s.Salt)
	return b
}

func (s *Slot) stretch(secret []byte) ([]byte, error) {
	switch s.KDF.Name {
	case "argon2id":
		// The settings come from storage we do not trust. Bound them so that a
		// malicious provider cannot exhaust this machine. Weakened settings gain
		// it nothing: they simply yield a key that does not open the slot.
		if s.KDF.Time < 1 || s.KDF.Time > 32 || s.KDF.Threads < 1 ||
			s.KDF.MemoryKiB < 8*uint32(s.KDF.Threads) || s.KDF.MemoryKiB > 1<<20 || len(s.Salt) < 16 {
			return nil, fmt.Errorf("key slot %s has unreasonable KDF settings", s.ID)
		}
		return argon2.IDKey(secret, s.Salt, s.KDF.Time, s.KDF.MemoryKiB, s.KDF.Threads, 32), nil
	case "hkdf-sha256":
		if s.Kind == SlotPassphrase {
			return nil, fmt.Errorf("key slot %s: a passphrase slot must use argon2id", s.ID)
		}
		return hkdf.Key(sha256.New, secret, s.Salt, "stowaway/v1/slot-wrap", 32)
	}
	return nil, fmt.Errorf("key slot %s uses unknown KDF %q", s.ID, s.KDF.Name)
}

// NewSlot wraps the master key under secret. kdf is used for passphrases only.
func NewSlot(m MasterKey, kind, secret, label string, kdf KDF, now time.Time) (*Slot, error) {
	if kind != SlotPassphrase {
		kdf = KDF{Name: "hkdf-sha256"}
	} else if kdf.Name == "" {
		kdf = DefaultKDF
	}
	s := &Slot{Version: 1, ID: RandomHex(16), Kind: kind, KDF: kdf, Salt: make([]byte, 32)}
	rand.Read(s.Salt)
	raw, err := secretBytes(kind, secret)
	if err != nil {
		return nil, err
	}
	wrapKey, err := s.stretch(raw)
	if err != nil {
		return nil, err
	}
	s.Wrapped = seal(aead(wrapKey), nil, m[:], s.ad())
	info, err := json.Marshal(SlotInfo{Label: label, Created: now.UTC().Truncate(time.Second), Digest: s.digest()})
	if err != nil {
		return nil, err
	}
	s.Info = m.Derive().SealMeta("slot-info", s.ID, info)
	return s, nil
}

// Unwrap recovers the master key, or returns ErrWrongSecret.
func (s *Slot) Unwrap(secret string) (MasterKey, error) {
	var m MasterKey
	if s.Version != 1 {
		return m, fmt.Errorf("key slot %s has version %d; this program is too old for it", s.ID, s.Version)
	}
	raw, err := secretBytes(s.Kind, secret)
	if err != nil {
		return m, err
	}
	wrapKey, err := s.stretch(raw)
	if err != nil {
		return m, err
	}
	b, err := open(aead(wrapKey), s.Wrapped, s.ad())
	if err != nil || len(b) != len(m) {
		return m, ErrWrongSecret
	}
	copy(m[:], b)
	return m, nil
}

// Describe opens the slot's private description. With ErrSlotDamaged, the
// description is valid but the slot is useless.
func (s *Slot) Describe(k *Keys) (SlotInfo, error) {
	var info SlotInfo
	b, err := k.OpenMeta("slot-info", s.ID, s.Info)
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return info, err
	}
	if !bytes.Equal(info.Digest, s.digest()) {
		return info, ErrSlotDamaged
	}
	return info, nil
}

func secretBytes(kind, secret string) ([]byte, error) {
	switch kind {
	case SlotPassphrase:
		if secret == "" {
			return nil, ErrWrongSecret
		}
		// The same passphrase typed on macOS and Windows can differ in bytes.
		return []byte(norm.NFKC.String(secret)), nil
	case SlotRecovery:
		return ParseRecoveryKey(secret)
	case SlotDevice:
		b, err := hex.DecodeString(secret)
		if err != nil || len(b) != 32 {
			return nil, ErrWrongSecret
		}
		return b, nil
	}
	return nil, fmt.Errorf("unknown key slot kind %q", kind)
}

// NewDeviceSecret returns a random secret for a device slot.
func NewDeviceSecret() string { return RandomHex(32) }

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// recoveryBytes is the size of a new recovery key, that of all other keys. The
// first ones had oldRecoveryBytes, and are still accepted.
const (
	recoveryBytes    = 32
	oldRecoveryBytes = 22
)

// NewRecoveryKey returns a random recovery key: 256 random bits and a 24-bit
// checksum, as fourteen groups of four characters without look-alikes.
func NewRecoveryKey() string { return NewRecoveryKeyWith(nil) }

// NewRecoveryKeyWith also mixes in extra randomness. See mixed.
func NewRecoveryKeyWith(extra []byte) string {
	return formatRecoveryKey(mixed(recoveryBytes, extra, "recovery-key"), 4)
}

func formatRecoveryKey(b []byte, group int) string {
	sum := sha256.Sum256(append([]byte("stowaway recovery key"), b...))
	b = append(b, sum[:3]...)
	var out strings.Builder
	var acc, bits uint
	n := 0
	for _, c := range b {
		acc, bits = acc<<8|uint(c), bits+8
		for bits >= 5 {
			bits -= 5
			if n > 0 && n%group == 0 {
				out.WriteByte('-')
			}
			out.WriteByte(crockford[acc>>bits&31])
			n++
		}
	}
	return out.String()
}

// ParseRecoveryKey accepts any case and spacing, reads O as 0 and I or L as 1,
// and reports typos through the checksum.
func ParseRecoveryKey(s string) ([]byte, error) {
	var b []byte
	var acc, bits uint
	n := 0
	for _, r := range strings.ToUpper(s) {
		switch r {
		case '-', ' ', '\t', '\r', '\n':
			continue
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		v := -1
		if r < utf8.RuneSelf {
			v = strings.IndexByte(crockford, byte(r))
		}
		if v < 0 {
			return nil, fmt.Errorf("%q cannot appear in a recovery key", r)
		}
		n++
		acc, bits = acc<<5|uint(v), bits+5
		if bits >= 8 {
			bits -= 8
			b = append(b, byte(acc>>bits))
		}
	}
	const chars, oldChars = (recoveryBytes + 3) * 8 / 5, (oldRecoveryBytes + 3) * 8 / 5
	if n != chars && n != oldChars {
		return nil, fmt.Errorf("a recovery key has %d characters, or %d if it is an old one, not %d", chars, oldChars, n)
	}
	key := b[:len(b)-3]
	sum := sha256.Sum256(append([]byte("stowaway recovery key"), key...))
	if string(sum[:3]) != string(b[len(key):]) {
		return nil, errors.New("the recovery key has a typo: its checksum does not match")
	}
	return key, nil
}

// SuggestPassphrase returns a random pronounceable passphrase with about 100
// bits of entropy, such as "kovim-datul-resob-pinag-lutef-bogar".
func SuggestPassphrase() string { return SuggestPassphraseWith(nil) }

// SuggestPassphraseWith also mixes in extra randomness. See mixed.
func SuggestPassphraseWith(extra []byte) string {
	const cons, vow = "bcdfghjklmnprstvz", "aeiou"
	var stream []byte
	pick := func(set string) byte {
		for {
			if len(stream) == 0 {
				stream = mixed(256, extra, "passphrase")
			}
			b := int(stream[0])
			stream = stream[1:]
			if b < 256-256%len(set) { // reject to avoid bias
				return set[b%len(set)]
			}
		}
	}
	var out strings.Builder
	for g := 0; g < 6; g++ {
		if g > 0 {
			out.WriteByte('-')
		}
		for i := 0; i < 5; i++ {
			if i%2 == 0 {
				out.WriteByte(pick(cons))
			} else {
				out.WriteByte(pick(vow))
			}
		}
	}
	return out.String()
}

// CheckPassphrase rejects passphrases that offline guessing would break.
func CheckPassphrase(p string) error {
	p = norm.NFKC.String(p)
	n := utf8.RuneCountInString(p)
	distinct := map[rune]bool{}
	for _, r := range p {
		distinct[r] = true
	}
	switch {
	case n < 12:
		return fmt.Errorf("the passphrase has %d characters; use at least 12, or let Stowaway suggest one", n)
	case len(distinct) < 6:
		return errors.New("the passphrase repeats too few characters")
	}
	return nil
}
