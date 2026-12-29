package crypto

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

var fastKDF = KDF{Name: "argon2id", Time: 1, MemoryKiB: 64, Threads: 1}

func TestBlobSeal(t *testing.T) {
	k := NewMasterKey().Derive()
	msg := []byte("attack at dawn")
	id := k.BlobID(Data, msg)
	ct := k.SealBlob(nil, Data, id, msg)
	if len(ct) != len(msg)+Overhead {
		t.Fatalf("overhead %d, want %d", len(ct)-len(msg), Overhead)
	}
	if got, err := k.OpenBlob(Data, id, ct); err != nil || !bytes.Equal(got, msg) {
		t.Fatal(got, err)
	}
	if bytes.Equal(ct, k.SealBlob(nil, Data, id, msg)) {
		t.Fatal("sealing the same blob twice must differ")
	}
	other := k.BlobID(Data, []byte("x"))
	if _, err := k.OpenBlob(Data, other, ct); !errors.Is(err, ErrAuth) {
		t.Error("accepted under another ID")
	}
	if _, err := k.OpenBlob(Tree, id, ct); !errors.Is(err, ErrAuth) {
		t.Error("accepted under another kind")
	}
	if _, err := NewMasterKey().Derive().OpenBlob(Data, id, ct); !errors.Is(err, ErrAuth) {
		t.Error("accepted under another key")
	}
	for i := range ct {
		bad := bytes.Clone(ct)
		bad[i] ^= 1
		if _, err := k.OpenBlob(Data, id, bad); !errors.Is(err, ErrAuth) {
			t.Fatalf("accepted with bit flipped at %d", i)
		}
	}
	for n := range ct {
		if _, err := k.OpenBlob(Data, id, ct[:n]); !errors.Is(err, ErrAuth) {
			t.Fatalf("accepted when truncated to %d", n)
		}
	}
}

func TestIDsAreKeyedAndSeparated(t *testing.T) {
	a, b := NewMasterKey().Derive(), NewMasterKey().Derive()
	msg := []byte("same content")
	if a.BlobID(Data, msg) != a.BlobID(Data, msg) {
		t.Error("IDs must be deterministic")
	}
	if a.BlobID(Data, msg) == b.BlobID(Data, msg) {
		t.Error("IDs must depend on the key")
	}
	if a.BlobID(Data, msg) == a.BlobID(Tree, msg) {
		t.Error("IDs must depend on the kind")
	}
}

func TestMetaBinding(t *testing.T) {
	k := NewMasterKey().Derive()
	ct := k.SealMeta("snapshot", "aa", []byte("hi"))
	if _, err := k.OpenMeta("snapshot", "aa", ct); err != nil {
		t.Fatal(err)
	}
	if _, err := k.OpenMeta("snapshot", "bb", ct); err == nil {
		t.Error("accepted under another name")
	}
	if _, err := k.OpenMeta("index", "aa", ct); err == nil {
		t.Error("accepted for another purpose")
	}
}

func TestSlots(t *testing.T) {
	m := NewMasterKey()
	secrets := map[string]string{
		SlotPassphrase: "correct horse battery",
		SlotRecovery:   NewRecoveryKey(),
		SlotDevice:     NewDeviceSecret(),
	}
	for kind, secret := range secrets {
		s, err := NewSlot(m, kind, secret, "My Laptop", fastKDF, time.Now())
		if err != nil {
			t.Fatal(kind, err)
		}
		j, _ := json.Marshal(s)
		if strings.Contains(string(j), "Laptop") {
			t.Error("the label is visible in storage")
		}
		var back Slot
		if err := json.Unmarshal(j, &back); err != nil {
			t.Fatal(err)
		}
		got, err := back.Unwrap(secret)
		if err != nil || got != m {
			t.Fatal(kind, err)
		}
		if info, err := back.Describe(m.Derive()); err != nil || info.Label != "My Laptop" {
			t.Error(info, err)
		}
		wrong := map[string]string{SlotPassphrase: "wrong", SlotRecovery: NewRecoveryKey(), SlotDevice: NewDeviceSecret()}[kind]
		if _, err := back.Unwrap(wrong); !errors.Is(err, ErrWrongSecret) {
			t.Errorf("%s: wrong secret gave %v", kind, err)
		}
		tampered := back
		tampered.KDF.Time++
		if _, err := tampered.Unwrap(secret); err == nil {
			t.Error("accepted with changed KDF settings")
		}
	}
}

func TestSlotLimits(t *testing.T) {
	s, err := NewSlot(NewMasterKey(), SlotPassphrase, "correct horse battery", "", fastKDF, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []KDF{
		{Name: "argon2id", Time: 1 << 30, MemoryKiB: 64, Threads: 1},
		{Name: "argon2id", Time: 1, MemoryKiB: 1 << 31, Threads: 1},
		{Name: "argon2id"}, {Name: "none"}, {Name: "hkdf-sha256"},
	} {
		s.KDF = k
		if _, err := s.Unwrap("correct horse battery"); err == nil {
			t.Errorf("accepted %+v", k)
		}
	}
}

func TestPassphraseNormalisation(t *testing.T) {
	m := NewMasterKey()
	s, err := NewSlot(m, SlotPassphrase, "caf\u00e9 passphrase", "", fastKDF, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Unwrap("cafe\u0301 passphrase"); err != nil || got != m {
		t.Fatal("composed and decomposed accents must be the same passphrase:", err)
	}
}

func TestRecoveryKey(t *testing.T) {
	for i := 0; i < 200; i++ {
		k := NewRecoveryKey()
		if len(k) != 69 {
			t.Fatalf("%q has length %d", k, len(k))
		}
		a, err := ParseRecoveryKey(k)
		if err != nil {
			t.Fatal(k, err)
		}
		sloppy := strings.NewReplacer("-", " ", "0", "o", "1", "l").Replace(strings.ToLower(k))
		b, err := ParseRecoveryKey(sloppy)
		if err != nil || !bytes.Equal(a, b) {
			t.Fatal(sloppy, err)
		}
	}
	k := []byte(NewRecoveryKey())
	if k[3] == 'A' {
		k[3] = 'B'
	} else {
		k[3] = 'A'
	}
	if _, err := ParseRecoveryKey(string(k)); err == nil {
		t.Error("typo not noticed")
	}
	for _, s := range []string{"", "short", strings.Repeat("U", 40), strings.Repeat("0", 41), "é"} {
		if _, err := ParseRecoveryKey(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestSuggestPassphrase(t *testing.T) {
	a, b := SuggestPassphrase(), SuggestPassphrase()
	if a == b || CheckPassphrase(a) != nil {
		t.Fatal(a, b)
	}
	if CheckPassphrase("hunter2") == nil || CheckPassphrase("aaaaaaaaaaaaaaaa") == nil {
		t.Error("weak passphrase accepted")
	}
	// Every word can come up, and none much more often than another.
	list := words()
	seen := map[string]int{}
	const rounds = 20000
	for range rounds {
		for _, w := range strings.Split(SuggestPassphrase(), "-") {
			seen[w]++
		}
	}
	if len(list) != 7772 || len(seen) != len(list) {
		t.Fatalf("%d of %d words came up", len(seen), len(list))
	}
	mean := float64(rounds*suggestedWords) / float64(len(list))
	chi := 0.0
	for _, w := range list {
		d := float64(seen[w]) - mean
		chi += d * d / mean
	}
	// Expected is about the number of words, give or take 125.
	if n := float64(len(list)); chi < n-1000 || chi > n+1000 {
		t.Errorf("uneven choice of words: %.0f", chi)
	}
}

// What the user adds changes nothing about the randomness of the system: the same
// addition never makes the same key.
func TestExtraRandomness(t *testing.T) {
	for _, extra := range [][]byte{nil, {}, []byte("x"), bytes.Repeat([]byte("move"), 1000)} {
		if a, b := NewMasterKeyWith(extra), NewMasterKeyWith(extra); a == b || a == (MasterKey{}) || b == (MasterKey{}) {
			t.Errorf("%d bytes: %x %x", len(extra), a, b)
		}
		k := NewRecoveryKeyWith(extra)
		if got, err := ParseRecoveryKey(k); err != nil || len(got) != 32 || k == NewRecoveryKeyWith(extra) {
			t.Errorf("%d bytes: %x %v", len(extra), got, err)
		}
		if p := SuggestPassphraseWith(extra); CheckPassphrase(p) != nil || strings.Count(p, "-") != suggestedWords-1 || p == SuggestPassphraseWith(extra) {
			t.Error(p)
		}
	}
}

// Keys printed by the first versions must open their backups for ever.
func TestOldRecoveryKey(t *testing.T) {
	raw := bytes.Repeat([]byte{7}, oldRecoveryBytes)
	k := formatRecoveryKey(bytes.Clone(raw), 5)
	if len(k) != 47 {
		t.Fatal(k)
	}
	if got, err := ParseRecoveryKey(k); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("%x %v", got, err)
	}
	if got, err := ParseRecoveryKey(NewRecoveryKey()); err != nil || len(got) != 32 {
		t.Errorf("%x %v", got, err)
	}
}

// Quantum computers break public key cryptography. Nothing that protects a
// stored backup may ever depend on it.
func TestOnlySymmetric(t *testing.T) {
	allowed := []string{"crypto/cipher", "crypto/hkdf", "crypto/hmac", "crypto/rand", "crypto/sha256", "crypto/subtle",
		"golang.org/x/crypto/argon2", "golang.org/x/crypto/chacha20poly1305", "stowaway/internal/crypto"}
	for _, dir := range []string{".", "../repo", "../migrate", "../storage/spread"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		if len(files) == 0 {
			t.Fatal(dir)
		}
		for _, name := range files {
			f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, i := range f.Imports {
				p := strings.Trim(i.Path.Value, `"`)
				if strings.Contains(p, "crypto") && !slices.Contains(allowed, p) {
					t.Errorf("%s uses %s", name, p)
				}
			}
		}
	}
	if chacha20poly1305.KeySize != 32 || len(MasterKey{}) != 32 || len(subkey(MasterKey{}, "x")) != 32 {
		t.Error("a key is shorter than 256 bits")
	}
}
