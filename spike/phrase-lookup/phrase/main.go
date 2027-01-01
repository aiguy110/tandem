// phrase is the Go side of the invite phrase spike: derive the keys from a phrase, build and
// sign the pkarr record without a pkarr library, and use HTTPS relays with net/http.
//
//	phrase make -n 20 -size 0      records as JSON lines (size 0 = a typical ticket)
//	phrase put|get -relay URL      relay side; records on stdin, one result per line
//	phrase sizes                   how large real addresses get
//	phrase kdf                     Argon2id timings
package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

type addr struct {
	ID     string   `json:"id"`
	Relays []string `json:"relays,omitempty"`
	Direct []string `json:"direct,omitempty"`
}

type body struct {
	ID   string `json:"id"`
	Addr addr   `json:"addr"`
}

type record struct {
	N       int    `json:"n"`
	Phrase  string `json:"phrase"`
	Pubkey  string `json:"pubkey"`
	Payload string `json:"payload"` // relay payload: signature, seq, DNS packet
	Value   int    `json:"value"`   // bytes counted against BEP 44's 1,000
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

var z32 = base32.NewEncoding("ybndrfg8ejkmcpqxot1uwisza345h769").WithPadding(base32.NoPadding)

type keys struct {
	sign    ed25519.PrivateKey
	encrypt []byte
	redeem  []byte
}

func root(phrase string, mem, t uint32) []byte {
	return argon2.IDKey([]byte(phrase), []byte("tandem invite phrase v1"), t, mem, 4, 32)
}

func derive(root []byte) keys {
	k := func(info string) []byte { return must(hkdf.Expand(sha256.New, root, info, 32)) }
	return keys{ed25519.NewKeyFromSeed(k("locate")), k("encrypt"), k("redeem")}
}

// packet is a DNS reply with one TXT record at _tandem.<public key>.
func packet(pub ed25519.PublicKey, data []byte) []byte {
	b := []byte{0, 0, 0x80, 0, 0, 0, 0, 1, 0, 0, 0, 0}
	for _, l := range []string{"_tandem", z32.EncodeToString(pub)} {
		b = append(append(b, byte(len(l))), l...)
	}
	b = append(b, 0, 0, 16, 0, 1, 0, 0, 0x0e, 0x10)
	var txt []byte
	for len(data) > 0 {
		n := min(255, len(data))
		txt = append(append(txt, byte(n)), data[:n]...)
		data = data[n:]
	}
	return append(binary.BigEndian.AppendUint16(b, uint16(len(txt))), txt...)
}

func seal(k keys, plain []byte) (payload []byte, value int) {
	pub := k.sign.Public().(ed25519.PublicKey)
	aead := must(chacha20poly1305.NewX(k.encrypt))
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	v := packet(pub, aead.Seal(nonce, nonce, plain, pub))
	seq := time.Now().UnixMicro()
	sig := ed25519.Sign(k.sign, append(fmt.Appendf(nil, "3:seqi%de1:v%d:", seq, len(v)), v...))
	return append(binary.BigEndian.AppendUint64(sig, uint64(seq)), v...), len(v)
}

func randHex(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }

func typical() body {
	return body{"inv-" + randHex(8), addr{randHex(32), []string{"https://use1-1.relay.n0.iroh.link./"}, []string{"203.0.113.77:51820"}}}
}

func phrase() string {
	w := make([]string, 5)
	for i := range w {
		w[i] = fmt.Sprintf("w%d", must(rand.Int(rand.Reader, big.NewInt(7776))))
	}
	return strings.Join(w, " ")
}

func main() {
	fs := flag.NewFlagSet("", flag.ExitOnError)
	n := fs.Int("n", 20, "")
	size := fs.Int("size", 0, "")
	relay := fs.String("relay", "", "")
	cold := fs.Bool("cold", true, "new connection per request")
	op := os.Args[1]
	fs.Parse(os.Args[2:])
	switch op {
	case "make":
		for i := range *n {
			p := phrase()
			k := derive(root(p, 64<<10, 3))
			plain := must(json.Marshal(typical()))
			if *size > 0 {
				plain = make([]byte, *size)
				rand.Read(plain)
			}
			payload, value := seal(k, plain)
			json.NewEncoder(os.Stdout).Encode(record{i, p, hex.EncodeToString(k.sign.Public().(ed25519.PublicKey)), hex.EncodeToString(payload), value})
		}
	case "put", "get":
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			var r record
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				panic(err)
			}
			if *cold {
				http.DefaultClient.CloseIdleConnections()
			}
			http.DefaultClient.Timeout = 60 * time.Second
			start := time.Now()
			out := relayDo(op, *relay, r)
			out["n"], out["ms"] = r.N, time.Since(start).Milliseconds()
			json.NewEncoder(os.Stdout).Encode(out)
		}
	case "sizes":
		k := derive(root(phrase(), 64<<10, 3))
		show := func(name string, b body) {
			plain := must(json.Marshal(b))
			_, v := seal(k, plain)
			fmt.Printf("%-44s plain %4d  value %4d\n", name, len(plain), v)
		}
		t := typical()
		show("typical: 1 relay, 1 IPv4", t)
		t.Addr.Direct = append(t.Addr.Direct, "[2603:900b:cc00:b09:c80b:513e:6135:73b1]:51820", "[2603:900b:cc00:b09:5208:ecc3:89a8:1746]:51820", "[2603:900b:cc00:b09:1111:ecc3:89a8:1746]:51820")
		show("1 relay, 1 IPv4, 3 IPv6", t)
		for len(must(json.Marshal(t))) < 2000 {
			_, v := seal(k, must(json.Marshal(t)))
			if v > 1000 {
				break
			}
			show(fmt.Sprintf("1 relay, %d direct", len(t.Addr.Direct)), t)
			t.Addr.Direct = append(t.Addr.Direct, "[2603:900b:cc00:b09:1111:ecc3:89a8:1746]:51820")
		}
		for s := 1000; ; s-- {
			if _, v := seal(k, make([]byte, s)); v <= 1000 {
				fmt.Println("largest plaintext that fits:", s)
				break
			}
		}
	case "kdf":
		for _, c := range [][2]uint32{{64 << 10, 3}, {256 << 10, 3}, {256 << 10, 4}} {
			start := time.Now()
			root(phrase(), c[0], c[1])
			fmt.Printf("argon2id m=%dMiB t=%d p=4: %v\n", c[0]>>10, c[1], time.Since(start).Round(time.Millisecond))
		}
	}
}

func relayDo(op, base string, r record) map[string]any {
	key, want := must(hex.DecodeString(r.Pubkey)), must(hex.DecodeString(r.Payload))
	url := strings.TrimSuffix(base, "/") + "/" + z32.EncodeToString(key)
	method, in := "GET", io.Reader(nil)
	if op == "put" {
		method, in = "PUT", bytes.NewReader(want)
	}
	resp, err := http.DefaultClient.Do(must(http.NewRequest(method, url, in)))
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	out := map[string]any{"ok": resp.StatusCode/100 == 2, "status": resp.StatusCode}
	if s := resp.Header.Get("Pkarr-Dht-Stored-Nodes"); s != "" {
		out["stored"] = s
	}
	if resp.StatusCode/100 != 2 {
		out["error"] = strings.TrimSpace(string(b[:min(len(b), 200)]))
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			out["retryAfter"] = ra
		}
	} else if op == "get" {
		out["ok"], out["found"] = bytes.Equal(b, want), true
	}
	return out
}
