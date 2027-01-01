package rendezvous

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// A record is a BEP 44 mutable item in the pkarr format: the value is a DNS
// reply with one TXT record, at _tandem.<public key>, that holds the nonce and
// the ciphertext.

// maxValue is BEP 44's limit of 1,000 bytes less the length prefix, which DHT
// nodes count too.
const maxValue = 996

const (
	sigSize = ed25519.SignatureSize
	seqSize = 8
)

var (
	// ErrTooLarge: the plaintext does not fit in a record.
	ErrTooLarge = errors.New("too much for one record")
	errInvalid  = errors.New("invalid record")
)

// Record is a signed, encrypted record with the public key it is stored under
// in front. Publishing it needs no secret.
type Record []byte

func (r Record) key() []byte     { return r[:ed25519.PublicKeySize] }
func (r Record) payload() []byte { return r[ed25519.PublicKeySize:] }

func (r Record) valid() bool {
	return len(r) > ed25519.PublicKeySize+sigSize+seqSize && verify(r.key(), r.payload())
}

// signed is what BEP 44 has signed.
func signed(seq uint64, value []byte) []byte {
	return append(fmt.Appendf(nil, "3:seqi%de1:v%d:", seq, len(value)), value...)
}

func verify(pub, payload []byte) bool {
	if len(payload) < sigSize+seqSize {
		return false
	}
	seq := binary.BigEndian.Uint64(payload[sigSize:])
	return ed25519.Verify(pub, signed(seq, payload[sigSize+seqSize:]), payload[:sigSize])
}

var z32 = base32.NewEncoding("ybndrfg8ejkmcpqxot1uwisza345h769").WithPadding(base32.NoPadding)

// packetHead is the DNS packet up to the length of the TXT data.
func packetHead(pub ed25519.PublicKey) []byte {
	b := []byte{0, 0, 0x80, 0, 0, 0, 0, 1, 0, 0, 0, 0} // a reply with one answer
	for _, label := range []string{"_tandem", z32.EncodeToString(pub)} {
		b = append(append(b, byte(len(label))), label...)
	}
	return append(b, 0, 0, 16, 0, 1, 0, 0, 0x0e, 0x10) // TXT, IN, one hour
}

// Seal makes the record for plain.
func (k Keys) Seal(plain []byte) (Record, error) {
	aead, err := chacha20poly1305.NewX(k.encrypt)
	if err != nil {
		return nil, err
	}
	pub := k.public()
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	var txt []byte
	for data := aead.Seal(nonce, nonce, plain, pub); len(data) > 0; {
		n := min(255, len(data))
		txt = append(append(txt, byte(n)), data[:n]...)
		data = data[n:]
	}
	value := packetHead(pub)
	if len(value)+2+len(txt) > maxValue {
		return nil, ErrTooLarge
	}
	value = append(binary.BigEndian.AppendUint16(value, uint16(len(txt))), txt...)
	seq := uint64(time.Now().UnixMicro())
	r := append(Record{}, pub...)
	r = append(r, ed25519.Sign(k.sign, signed(seq, value))...)
	return append(binary.BigEndian.AppendUint64(r, seq), value...), nil
}

// open checks and decrypts what a lookup returned.
func (k Keys) open(payload []byte) ([]byte, error) {
	pub := k.public()
	if !verify(pub, payload) {
		return nil, errInvalid
	}
	txt, ok := bytes.CutPrefix(payload[sigSize+seqSize:], packetHead(pub))
	if !ok || len(txt) < 2 || int(binary.BigEndian.Uint16(txt)) != len(txt)-2 {
		return nil, errInvalid
	}
	var data []byte
	for txt = txt[2:]; len(txt) > 0; {
		n := int(txt[0])
		if len(txt) < 1+n {
			return nil, errInvalid
		}
		data = append(data, txt[1:1+n]...)
		txt = txt[1+n:]
	}
	aead, err := chacha20poly1305.NewX(k.encrypt)
	if err != nil {
		return nil, err
	}
	if len(data) < aead.NonceSize() {
		return nil, errInvalid
	}
	plain, err := aead.Open(nil, data[:aead.NonceSize()], data[aead.NonceSize():], pub)
	if err != nil {
		return nil, errInvalid
	}
	return plain, nil
}
