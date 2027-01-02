package invites

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/iroh"
	"github.com/aiguy110/tandem/internal/rendezvous"
	"github.com/aiguy110/tandem/internal/store"
)

// An invite can be handed over as a phrase (docs/federation.md, "Invite
// phrases"). The phrase gives the ticket's secret, and the keys to a published
// record with the rest of the ticket. From there on it is an ordinary ticket.

const (
	// phraseLifetime is how long an unused phrase works. The link keeps the
	// lifetime of the invite.
	phraseLifetime = time.Hour
	// republishEvery keeps a record on the DHT, whose nodes come and go and
	// drop it after about two hours. republishSoon is for a record that fewer
	// nodes have than are needed to find it reliably.
	republishEvery = 20 * time.Minute
	republishSoon  = 2 * time.Minute
)

// What a phrase's record is for.
const (
	kindAgent  = "agent"
	kindHost   = "host"
	kindMinion = "minion"
)

var (
	errAgentPhrase  = errors.New("this phrase invites an agent; enter it with an agent's external links")
	errHostPhrase   = errors.New("this phrase pairs hosts; enter it in Fleet View")
	errMinionPhrase = errors.New("this phrase invites a minion; enter it with tandem minion")
)

// phraseRecord is the plaintext of a published record.
type phraseRecord struct {
	Kind string       `json:"kind"`
	ID   string       `json:"id"`
	Addr iroh.Address `json:"addr"`
}

// newPhrase makes a ticket that a phrase stands for, and publishes its record.
// It returns once the record can be found.
func (s *Service) newPhrase(ctx context.Context, kind string) (ticket, string, []byte, error) {
	fail := func(err error) (ticket, string, []byte, error) { return ticket{}, "", nil, err }
	addr, err := s.reachable(ctx)
	if err != nil {
		return fail(err)
	}
	phrase := rendezvous.NewPhrase()
	keys := rendezvous.Derive(phrase)
	t := ticket{ID: randomID(), Secret: keys.Redeem, Addr: addr}
	record, err := sealTicket(keys, t, kind)
	if err != nil {
		return fail(err)
	}
	nodes, err := s.rdv.Publish(ctx, record)
	if err != nil {
		slog.Warn("invite phrase could not be published", "grant", t.ID, "error", err)
		return fail(errors.Join(errors.New("the phrase could not be published, so nobody could use it; create a ticket instead, or try again"), err))
	}
	s.publishAgain(t.ID, nodes)
	return t, phrase, record, nil
}

// sealTicket makes the record for t. Direct addresses that do not fit are left
// out.
func sealTicket(keys rendezvous.Keys, t ticket, kind string) (rendezvous.Record, error) {
	r := phraseRecord{Kind: kind, ID: t.ID, Addr: t.Addr}
	for {
		plain, err := json.Marshal(r)
		if err != nil {
			return nil, err
		}
		record, err := keys.Seal(plain)
		if !errors.Is(err, rendezvous.ErrTooLarge) || len(r.Addr.Direct) == 0 {
			return record, err
		}
		r.Addr.Direct = r.Addr.Direct[:len(r.Addr.Direct)-1]
	}
}

// publishAgain plans the next publication of a record that nodes DHT nodes
// have now.
func (s *Service) publishAgain(id string, nodes int) {
	wait := republishEvery
	if nodes < rendezvous.Enough {
		wait = republishSoon
	}
	s.mu.Lock()
	s.publish[id] = s.now().Add(wait)
	s.mu.Unlock()
}

// openPhrase is the record of an unused phrase.
type openPhrase struct {
	id     string
	record rendezvous.Record
}

func openPhrases(now time.Time, links []store.PeerLink, hosts []store.HostLink) []openPhrase {
	var out []openPhrase
	for _, l := range links {
		if l.State == store.PeerLinkIssued && len(l.PhraseRecord) > 0 && now.UnixMilli() < l.Deadline() {
			out = append(out, openPhrase{l.ID, l.PhraseRecord})
		}
	}
	for _, l := range hosts {
		if l.State == store.PeerLinkIssued && len(l.PhraseRecord) > 0 && now.UnixMilli() < l.ExpiresAt {
			out = append(out, openPhrase{l.ID, l.PhraseRecord})
		}
	}
	return out
}

// toPublish returns the phrases whose record is due. After a restart that is
// every unused phrase.
func (s *Service) toPublish(now time.Time, phrases []openPhrase) []openPhrase {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []openPhrase
	open := make(map[string]bool)
	for _, p := range phrases {
		open[p.id] = true
		if !now.Before(s.publish[p.id]) {
			s.publish[p.id] = now.Add(republishSoon) // until this one is done
			due = append(due, p)
		}
	}
	for id, at := range s.publish {
		// One that is not stored yet was planned a moment ago.
		if !open[id] && now.After(at) {
			delete(s.publish, id)
		}
	}
	return due
}

func (s *Service) republish(ctx context.Context, p openPhrase) {
	nodes, err := s.rdv.Publish(ctx, p.record)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("invite phrase could not be published again", "grant", p.id, "retry_in", republishSoon, "error", err)
		}
		return
	}
	slog.Info("invite phrase published again", "grant", p.id, "nodes", nodes)
	s.publishAgain(p.id, nodes)
}

// found is a ticket that a phrase led to.
type found struct {
	ticket ticket
	kind   string
	at     time.Time
}

// of returns the ticket if it is of the kind that is asked for.
func (f found) of(kind string) (ticket, error) {
	switch {
	case f.kind == kind:
		return f.ticket, nil
	case f.kind == kindAgent:
		return ticket{}, errAgentPhrase
	case f.kind == kindMinion:
		return ticket{}, errMinionPhrase
	}
	return ticket{}, errHostPhrase
}

func phraseKey(phrase string) [32]byte { return sha256.Sum256([]byte(phrase)) }

// resolve reads a ticket of one kind, or looks up the one that a phrase stands
// for. Unless fresh is set it uses what an earlier lookup found.
func (s *Service) resolve(ctx context.Context, text, kind string, fresh bool) (ticket, error) {
	if strings.HasPrefix(strings.TrimSpace(text), "tandem-") {
		if kind == kindMinion {
			return ticket{}, errors.New("a minion joins with an invite phrase")
		}
		prefix := ticketPrefix
		if kind == kindHost {
			prefix = hostTicketPrefix
		}
		return s.parse(text, prefix)
	}
	phrase, err := rendezvous.ParsePhrase(text)
	if errors.Is(err, rendezvous.ErrNotPhrase) {
		return ticket{}, errors.New("this is neither a complete Tandem ticket nor a phrase of four words")
	}
	if err != nil {
		return ticket{}, err
	}
	now := s.now()
	s.mu.Lock()
	for k, f := range s.found {
		if now.Sub(f.at) > phraseLifetime {
			delete(s.found, k)
		}
	}
	f, ok := s.found[phraseKey(phrase)]
	s.mu.Unlock()
	if ok && !fresh {
		return f.of(kind)
	}
	f, err = s.lookup(ctx, phrase)
	if err != nil {
		slog.Warn("invite phrase lookup failed", "took", s.now().Sub(now).Round(time.Millisecond), "error", err)
		return ticket{}, err
	}
	slog.Info("invite phrase found", "grant", f.ticket.ID, "kind", f.kind, "peer_endpoint", f.ticket.Addr.ID, "took", s.now().Sub(now).Round(time.Millisecond))
	s.mu.Lock()
	s.found[phraseKey(phrase)] = f
	s.mu.Unlock()
	return f.of(kind)
}

func (s *Service) lookup(ctx context.Context, phrase string) (found, error) {
	s.touch() // the DHT lookup runs in the endpoint's process
	s.mu.Lock()
	s.up = true
	s.mu.Unlock()
	keys := rendezvous.Derive(phrase)
	plain, err := s.rdv.Lookup(ctx, keys)
	if errors.Is(err, rendezvous.ErrNotFound) {
		return found{}, errors.New("no invite was found for this phrase; check the words, and ask for a new one if it is more than an hour old")
	}
	if err != nil {
		return found{}, err
	}
	var r phraseRecord
	if json.Unmarshal(plain, &r) != nil || r.ID == "" || r.Addr.ID == "" || r.Kind != kindAgent && r.Kind != kindHost && r.Kind != kindMinion {
		return found{}, errors.New("the invite for this phrase is unreadable; the other host may run a newer Tandem")
	}
	if r.Addr.ID == s.tr.ID() {
		return found{}, errOwnInvite
	}
	return found{ticket{ID: r.ID, Secret: keys.Redeem, Addr: r.Addr}, r.Kind, s.now()}, nil
}
