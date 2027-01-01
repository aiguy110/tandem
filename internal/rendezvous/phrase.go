// Package rendezvous lets two hosts meet through a short phrase that one user
// reads to the other (docs/federation.md, "Invite phrases"). One host encrypts
// and signs a small record with keys derived from the phrase and publishes it
// on the BitTorrent DHT. The other derives the same keys, which tell it where
// to look and how to decrypt. What a record says is the caller's business.
//
// A phrase, and the keys derived from it, never go into a log or the store.
package rendezvous

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/crypto/argon2"
)

// Words is how many words a phrase has: about 52 bits. With the cost of Derive
// that is enough even against a table of phrases made in advance, which the
// fixed salt allows. Three words would not be.
const Words = 4

// wordList is the EFF's large word list for passphrases, without the dice
// numbers (https://www.eff.org/dice), licensed CC BY 3.0 US. It is sorted.
// Both hosts need the same list.
//
//go:embed words.txt
var wordList string

var words = sync.OnceValue(func() []string { return strings.Fields(wordList) })

// ErrNotPhrase: the text does not look like a phrase at all.
var ErrNotPhrase = errors.New("this is not a phrase")

// NewPhrase returns random words, separated by spaces.
func NewPhrase() string {
	list := words()
	out := make([]string, Words)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(list))))
		if err != nil {
			panic(err) // crypto/rand does not fail
		}
		out[i] = list[n.Int64()]
	}
	return strings.Join(out, " ")
}

// ParsePhrase reads a phrase as a person types it and returns it as NewPhrase
// wrote it.
func ParsePhrase(s string) (string, error) {
	var out []string
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == '.' }) {
		if known(f) { // a few words have a hyphen
			out = append(out, f)
			continue
		}
		for _, w := range strings.Split(f, "-") {
			if w != "" {
				out = append(out, w)
			}
		}
	}
	for _, w := range out {
		if len(w) > 20 || strings.ContainsFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && r != '-' }) {
			return "", ErrNotPhrase
		}
	}
	if len(out) < 2 {
		return "", ErrNotPhrase
	}
	for _, w := range out {
		if !known(w) {
			return "", unknownWord(w)
		}
	}
	if len(out) != Words {
		return "", fmt.Errorf("a phrase has %d words, this one has %d", Words, len(out))
	}
	return strings.Join(out, " "), nil
}

func known(w string) bool {
	_, ok := slices.BinarySearch(words(), w)
	return ok
}

// Keys is what a phrase turns into.
type Keys struct {
	sign    ed25519.PrivateKey // its public key is where the record is
	encrypt []byte
	// Redeem is a secret of 32 bytes that proves knowledge of the phrase. The
	// record does not help to compute it.
	Redeem []byte
}

// One derivation takes 256 MiB, so they wait for each other.
var deriving sync.Mutex

// Derive turns a phrase into its keys. It is slow on purpose: the record is
// public, so a phrase can be guessed offline. Every parameter is fixed, because
// the other host knows only the phrase.
func Derive(phrase string) Keys {
	deriving.Lock()
	root := argon2.IDKey([]byte(phrase), []byte("tandem invite phrase v1"), 3, 256<<10, 4, 32)
	deriving.Unlock()
	expand := func(info string) []byte {
		k, err := hkdf.Expand(sha256.New, root, info, 32)
		if err != nil {
			panic(err) // only for a length that is too large
		}
		return k
	}
	return Keys{sign: ed25519.NewKeyFromSeed(expand("locate")), encrypt: expand("encrypt"), Redeem: expand("redeem")}
}

func (k Keys) public() ed25519.PublicKey { return k.sign.Public().(ed25519.PublicKey) }

// unknownWord is a word no phrase has. It is likely a misspelt part of a real
// phrase, so logs leave it out.
type unknownWord string

func (w unknownWord) Error() string {
	return fmt.Sprintf("%q is not one of the words that phrases use; check its spelling", string(w))
}

func (unknownWord) LogValue() slog.Value {
	return slog.StringValue("a word is not one that phrases use")
}
