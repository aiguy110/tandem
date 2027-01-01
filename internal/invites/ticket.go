package invites

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"unicode"

	"github.com/aiguy110/tandem/internal/iroh"
)

const (
	ticketPrefix     = "tandem-invite-1:"
	hostTicketPrefix = "tandem-host-1:"
	maxTicketSize    = 4096
	secretSize       = 32
)

var (
	errBadTicket     = errors.New("this is not a complete Tandem ticket; copy it again")
	errInviteTicket  = errors.New("this ticket invites an agent; enter it with an agent's external links")
	errPairingTicket = errors.New("this ticket pairs hosts; enter it in Fleet View")
	errOwnInvite     = errors.New("this was created on this host; enter it on the other one")
)

// ticket is what the issuer's user hands over. The secret proves it, so a
// ticket never goes into a log, an error or the store.
type ticket struct {
	ID     string       `json:"id"`
	Secret []byte       `json:"secret"`
	Addr   iroh.Address `json:"addr"`
}

func (t ticket) encode(prefix string) (string, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// parseTicket accepts a ticket of one kind as pasted: chat apps and terminals
// wrap long lines.
func parseTicket(s, prefix string) (ticket, error) {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	raw, ok := strings.CutPrefix(s, prefix)
	switch {
	case !ok && strings.HasPrefix(s, ticketPrefix):
		return ticket{}, errInviteTicket
	case !ok && strings.HasPrefix(s, hostTicketPrefix):
		return ticket{}, errPairingTicket
	case !ok || len(s) > maxTicketSize:
		return ticket{}, errBadTicket
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return ticket{}, errBadTicket
	}
	var t ticket
	if json.Unmarshal(b, &t) != nil || t.ID == "" || len(t.Secret) != secretSize || t.Addr.ID == "" {
		return ticket{}, errBadTicket
	}
	return t, nil
}

// verifier is what the issuer stores instead of the secret. The secret is
// random, so a plain hash is enough.
func verifier(secret []byte) []byte {
	sum := sha256.Sum256(secret)
	return sum[:]
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// shareable drops the direct addresses a peer outside this network cannot use:
// they would only tell it about the LAN, VPN and containers here. Peers on one
// network still find each other through a relay. Without any relay the private
// addresses are the only way in, so they stay.
func shareable(a iroh.Address, relayed bool) iroh.Address {
	out := iroh.Address{ID: a.ID, Relays: a.Relays}
	for _, d := range a.Direct {
		ap, err := netip.ParseAddrPort(d)
		if err != nil {
			continue
		}
		ip := ap.Addr().Unmap()
		if !ip.IsGlobalUnicast() || relayed && (ip.IsPrivate() || cgnat.Contains(ip)) {
			continue
		}
		out.Direct = append(out.Direct, d)
	}
	return out
}
