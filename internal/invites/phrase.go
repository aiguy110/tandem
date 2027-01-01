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

// kindAgent marks the record of an agent invite.
const kindAgent = "agent"

// phraseRecord is the plaintext of a published record.
type phraseRecord struct {
	Kind string       `json:"kind"`
	ID   string       `json:"id"`
	Addr iroh.Address `json:"addr"`
}

// newPhrase makes a ticket that a phrase stands for, and publishes its record.
// It returns once the record can be found.
func (s *Service) newPhrase(ctx context.Context) (ticket, string, []byte, error) {
	fail := func(err error) (ticket, string, []byte, error) { return ticket{}, "", nil, err }
	addr, err := s.reachable(ctx)
	if err != nil {
		return fail(err)
	}
	phrase := rendezvous.NewPhrase()
	keys := rendezvous.Derive(phrase)
	t := ticket{ID: randomID(), Secret: keys.Redeem, Addr: addr}
	record, err := sealTicket(keys, t)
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
func sealTicket(keys rendezvous.Keys, t ticket) (rendezvous.Record, error) {
	r := phraseRecord{Kind: kindAgent, ID: t.ID, Addr: t.Addr}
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

// toPublish returns the invites whose record is due. After a restart that is
// every unused phrase.
func (s *Service) toPublish(now time.Time, links []store.PeerLink) []store.PeerLink {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []store.PeerLink
	open := make(map[string]bool)
	for _, l := range links {
		if l.State != store.PeerLinkIssued || len(l.PhraseRecord) == 0 || now.UnixMilli() >= l.Deadline() {
			continue
		}
		open[l.ID] = true
		if !now.Before(s.publish[l.ID]) {
			s.publish[l.ID] = now.Add(republishSoon) // until this one is done
			due = append(due, l)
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

func (s *Service) republish(ctx context.Context, l store.PeerLink) {
	nodes, err := s.rdv.Publish(ctx, l.PhraseRecord)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("invite phrase could not be published again", "grant", l.ID, "retry_in", republishSoon, "error", err)
		}
		return
	}
	slog.Info("invite phrase published again", "grant", l.ID, "nodes", nodes)
	s.publishAgain(l.ID, nodes)
}

// found is a ticket that a phrase led to.
type found struct {
	ticket ticket
	at     time.Time
}

func phraseKey(phrase string) [32]byte { return sha256.Sum256([]byte(phrase)) }

// resolve reads a ticket, or looks up the one that a phrase stands for. Unless
// fresh is set it uses what an earlier lookup found.
func (s *Service) resolve(ctx context.Context, text string, fresh bool) (ticket, error) {
	if strings.HasPrefix(strings.TrimSpace(text), "tandem-") {
		return s.parse(text, ticketPrefix)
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
		return f.ticket, nil
	}
	t, err := s.lookup(ctx, phrase)
	if err != nil {
		slog.Warn("invite phrase lookup failed", "took", s.now().Sub(now).Round(time.Millisecond), "error", err)
		return ticket{}, err
	}
	slog.Info("invite phrase found", "grant", t.ID, "peer_endpoint", t.Addr.ID, "took", s.now().Sub(now).Round(time.Millisecond))
	s.mu.Lock()
	s.found[phraseKey(phrase)] = found{t, s.now()}
	s.mu.Unlock()
	return t, nil
}

func (s *Service) lookup(ctx context.Context, phrase string) (ticket, error) {
	s.touch() // the DHT lookup runs in the endpoint's process
	s.mu.Lock()
	s.up = true
	s.mu.Unlock()
	keys := rendezvous.Derive(phrase)
	plain, err := s.rdv.Lookup(ctx, keys)
	if errors.Is(err, rendezvous.ErrNotFound) {
		return ticket{}, errors.New("no invite was found for this phrase; check the words, and ask for a new one if it is more than an hour old")
	}
	if err != nil {
		return ticket{}, err
	}
	var r phraseRecord
	if json.Unmarshal(plain, &r) != nil || r.ID == "" || r.Addr.ID == "" {
		return ticket{}, errors.New("the invite for this phrase is unreadable; the other host may run a newer Tandem")
	}
	if r.Kind != kindAgent {
		return ticket{}, errors.New("this phrase is not for an agent invite")
	}
	if r.Addr.ID == s.tr.ID() {
		return ticket{}, errOwnInvite
	}
	return ticket{ID: r.ID, Secret: keys.Redeem, Addr: r.Addr}, nil
}
