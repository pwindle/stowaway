package crypto

import (
	_ "embed"
	"strings"
	"sync"
)

// The EFF large word list for passphrases, by Joseph Bonneau, unchanged:
// https://www.eff.org/dice, licensed CC BY (https://www.eff.org/copyright).
// Its words were chosen because most people know them.
//
//go:embed eff_large_wordlist.txt
var wordList string

// words returns the list without its dice numbers, and without the four words
// that have a hyphen, which is what separates the words of a passphrase.
var words = sync.OnceValue(func() []string {
	var out []string
	for line := range strings.Lines(wordList) {
		if _, w, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && !strings.Contains(w, "-") {
			out = append(out, w)
		}
	}
	return out
})

const suggestedWords = 8 // of nearly 13 bits each

// SuggestPassphrase returns random ordinary words with about 103 bits of
// entropy, such as "cupcake-lantern-...".
func SuggestPassphrase() string { return SuggestPassphraseWith(nil) }

// SuggestPassphraseWith also mixes in extra randomness. See mixed.
func SuggestPassphraseWith(extra []byte) string {
	list := words()
	var stream []byte
	out := make([]string, 0, suggestedWords)
	for len(out) < suggestedWords {
		if len(stream) < 2 {
			stream = mixed(256, extra, "passphrase")
		}
		n := int(stream[0])<<8 | int(stream[1])
		stream = stream[2:]
		if n < 1<<16-1<<16%len(list) { // reject to avoid bias
			out = append(out, list[n%len(list)])
		}
	}
	return strings.Join(out, "-")
}
