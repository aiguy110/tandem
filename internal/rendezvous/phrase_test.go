package rendezvous

import (
	"bytes"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

func TestWordList(t *testing.T) {
	list := words()
	if len(list) != 7776 || !slices.IsSorted(list) || len(slices.Compact(slices.Clone(list))) != len(list) {
		t.Fatalf("%d words; they must be 7776, sorted and unique", len(list))
	}
	for range 50 {
		phrase := NewPhrase()
		if got, err := ParsePhrase(phrase); err != nil || got != phrase {
			t.Fatalf("a new phrase reads back as %q, %v", got, err)
		}
	}
}

func TestParsePhrase(t *testing.T) {
	for in, want := range map[string]string{
		"  Abacus, ZOOM.\n  yo-yo, t-shirt ": "abacus zoom yo-yo t-shirt",
		"abacus-zoom-abdomen-abide":          "abacus zoom abdomen abide",
	} {
		if got, err := ParsePhrase(in); err != nil || got != want {
			t.Errorf("ParsePhrase(%q) = %q, %v", in, got, err)
		}
	}
	for in, want := range map[string]string{
		"abacus zoom abdomen abidng": `"abidng"`, // names the word to fix
		"abacus zoom abdomen":        "has 3",
	} {
		if _, err := ParsePhrase(in); err == nil || errors.Is(err, ErrNotPhrase) || !strings.Contains(err.Error(), want) {
			t.Errorf("ParsePhrase(%q) = %v, want %s", in, err, want)
		}
	}
	for _, in := range []string{"", "abacus", "tandem-invite-1:eyJpZCI6", "eyJpZCI6IjEyMyJ9 eyJpZCI6IjEyMyJ9"} {
		if _, err := ParsePhrase(in); !errors.Is(err, ErrNotPhrase) {
			t.Errorf("ParsePhrase(%q) = %v", in, err)
		}
	}
}

// Hosts of different versions must derive the same keys from a phrase.
func TestDeriveIsFixed(t *testing.T) {
	k := Derive("abacus zoom yo-yo t-shirt")
	for name, c := range map[string]struct {
		got  []byte
		want string
	}{
		"public":  {k.public(), "50c87a4381dd7a1a475d96c0a4303d6f8c25d36707c32e272f05e603dea53d27"},
		"encrypt": {k.encrypt, "31ae9e612aae7d016d8c512d2e8963f762f4b1115677367618c135f7868d3565"},
		"redeem":  {k.Redeem, "225646042e4b972549f94ef1764a0f94ea401401c8027f7c97c3f7ee2da61d1f"},
	} {
		if got := hex.EncodeToString(c.got); got != c.want {
			t.Errorf("%s = %s", name, got)
		}
	}
}

func TestRecord(t *testing.T) {
	k, other := testKeys(1), testKeys(2)
	plain := []byte(`{"id":"invite"}`)
	r, err := k.Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !r.valid() || bytes.Contains(r, []byte("invite")) {
		t.Fatal("the record must be signed and encrypted")
	}
	if got, err := k.open(r.payload()); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open = %q, %v", got, err)
	}
	for i := range r.payload() {
		bad := bytes.Clone(r.payload())
		bad[i] ^= 1
		if _, err := k.open(bad); err == nil {
			t.Fatalf("a record with byte %d changed opened", i)
		}
	}
	for n := range len(r.payload()) {
		if _, err := k.open(r.payload()[:n]); err == nil {
			t.Fatalf("the first %d bytes of a record opened", n)
		}
	}
	if _, err := other.open(r.payload()); err == nil {
		t.Fatal("another phrase opened the record")
	}

	// The largest record that fits stays within what DHT nodes accept.
	size := 0
	for n := 1; ; n++ {
		r, err := k.Seal(make([]byte, n))
		if errors.Is(err, ErrTooLarge) {
			break
		}
		if got, openErr := k.open(r.payload()); err != nil || openErr != nil || len(got) != n {
			t.Fatalf("%d bytes: %v, %v", n, err, openErr)
		}
		size = len(r.payload()) - sigSize - seqSize
	}
	if size < maxValue-1 || size > maxValue {
		t.Fatalf("the largest value has %d bytes", size)
	}
}

func TestUnknownWordStaysOutOfLogs(t *testing.T) {
	_, err := ParsePhrase("abacuz zoom yo-yo t-shirt")
	if err == nil || !strings.Contains(err.Error(), "abacuz") {
		t.Fatalf("error = %v", err)
	}
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Warn("failed", "error", err)
	if strings.Contains(out.String(), "abacuz") || !strings.Contains(out.String(), "phrases use") {
		t.Fatalf("logged %s", out.String())
	}
}
