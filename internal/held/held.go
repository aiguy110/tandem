// Package held keeps messages that mention agents this host has invited but
// not met yet (docs/federation.md, "Agent invites"). The user writes such a
// mention as @ad-hoc-peer:<start of the invite's ID>. The message waits here
// until every invite it mentions is an active link. Then the mentions become
// the peers' names and it goes out once, as a prompt or a quick send. When a
// link never comes the message stays until the user decides.
package held

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	paddlerPrefix = "paddler:"
	// keep is how long messages are stored: longer than any invite lasts, and
	// ended ones are listed (invites.MaxLifetime, and as long again).
	keep       = 2 * invites.MaxLifetime
	pruneEvery = 6 * time.Hour
)

// tokenPattern is a mention tied to an invite. ui/src/adHocPeer.ts has the
// same one.
var tokenPattern = regexp.MustCompile(`@ad-hoc-peer:([0-9a-f]{8})\b`)

// Payload is what a held message will send.
type Payload struct {
	Text string `json:"text,omitempty"`
	// Blocks are a prompt's; nil sends Text.
	Blocks []agentadapter.PromptBlock `json:"blocks,omitempty"`
	// Files and Session are a quick send's.
	Files   []orchestration.StagedFile      `json:"files,omitempty"`
	Session *orchestration.SessionOverrides `json:"session,omitempty"`
}

// texts returns the user-typed texts that may mention agents.
func (p *Payload) texts() []*string {
	out := []*string{&p.Text}
	for i := range p.Blocks {
		switch p.Blocks[i].Type {
		case "text":
			out = append(out, &p.Blocks[i].Text)
		case "quote":
			out = append(out, &p.Blocks[i].Comment)
		}
	}
	return out
}

// tokens returns the invite ID starts p mentions, each once.
func (p *Payload) tokens() []string {
	var out []string
	for _, t := range p.texts() {
		for _, m := range tokenPattern.FindAllStringSubmatch(*t, -1) {
			if !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// rewrite replaces whole mentions by to, keyed by ID start.
func (p *Payload) rewrite(to map[string]string) {
	for _, t := range p.texts() {
		*t = tokenPattern.ReplaceAllStringFunc(*t, func(m string) string {
			if r, ok := to[m[len(m)-8:]]; ok {
				return r
			}
			return m
		})
	}
}

// Invite is an invite a message waits for. State and EndReason are those of
// invites.Info; an invite that is no longer stored has ended and has no ID.
//
//ts:name HeldInvite
type Invite struct {
	Token string `json:"token"` // as mentioned: the start of ID
	invites.Info
}

// Info is a held message as the UI shows it: a prompt to a session, or a quick
// send to a paddler (Slug).
//
//ts:name HeldMessage
type Info struct {
	ID        string                     `json:"id"`
	SessionID string                     `json:"sessionId,omitempty"`
	Slug      string                     `json:"slug,omitempty"`
	State     string                     `json:"state" ts:"'waiting' | 'sending' | 'failed' | 'done'"`
	Error     string                     `json:"error,omitempty"`
	Text      string                     `json:"text,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	Files     []orchestration.StagedFile `json:"files,omitempty"`
	CreatedAt int64                      `json:"createdAt"`
	Invites   []Invite                   `json:"invites" ts:"nonnull"`
}

// Invites finds an agent's invite by the start of its ID; nil if there is none.
type Invites interface {
	Find(agent, prefix string) (*invites.Info, error)
}

// QuickSend admits quick sends whose files were staged when they were held.
type QuickSend interface {
	StageQuickSend(id string, files []orchestration.QuickSendAttachment) ([]orchestration.StagedFile, error)
	UnstageQuickSend(id string)
	QuickSendStaged(slug, id, text string, files []orchestration.StagedFile, overrides *orchestration.SessionOverrides) (inserted bool, err error)
}

type Options struct {
	Store     *store.Store
	Invites   Invites
	QuickSend QuickSend
	// Prompt queues a user's prompt to a session, at most once per requestID.
	Prompt func(ctx context.Context, sessionID, requestID string, blocks []agentadapter.PromptBlock) error
	// OnChange is called when what List returns changed.
	OnChange func()
	Now      func() time.Time
}

type Service struct {
	o    Options
	wake chan struct{}

	mu   sync.Mutex      // guards changes of a stored message and busy
	busy map[string]bool // endpoints a delivery is running for
	wg   sync.WaitGroup
}

func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.OnChange == nil {
		o.OnChange = func() {}
	}
	return &Service{o: o, wake: make(chan struct{}, 1), busy: map[string]bool{}}
}

// Wake has Run look for messages that can go out. It never blocks.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run sends messages whose links are up, until ctx ends. Sessions must have
// been restored.
func (s *Service) Run(ctx context.Context) {
	s.recover()
	s.prune()
	tick := time.NewTicker(pruneEvery)
	defer tick.Stop()
	for {
		s.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.prune()
		case <-s.wake:
		}
	}
}

func (s *Service) prune() {
	if err := s.o.Store.PruneHeldMessages(s.o.Now().Add(-keep).UnixMilli()); err != nil {
		slog.Error("old held messages could not be removed", "error", err)
	}
}

// recover takes up deliveries a restart interrupted. They keep their request
// ID, so one that did go out is not sent again.
func (s *Service) recover() {
	rows, err := s.o.Store.HeldMessages()
	if err != nil {
		slog.Error("held messages lookup failed", "error", err)
		return
	}
	for _, m := range rows {
		if m.State != store.HeldSending {
			continue
		}
		m.State = store.HeldWaiting
		_, err := s.o.Store.UpdateHeldMessage(m, store.HeldSending)
		slog.Info("held message delivery resumed after a restart", "held_id", m.ID, "endpoint", m.LocalAgent, "error", err)
	}
}

// pass starts deliveries. Messages for one agent go out in the order they were
// written; a slow agent does not hold up the others.
func (s *Service) pass(ctx context.Context) {
	rows, err := s.o.Store.HeldMessages()
	if err != nil {
		slog.Error("held messages lookup failed", "error", err)
		return
	}
	ready := map[string][]string{}
	for _, m := range rows {
		if m.State != store.HeldWaiting {
			continue
		}
		if ok, _, err := s.linked(m); err != nil {
			slog.Error("held message could not be checked", "held_id", m.ID, "endpoint", m.LocalAgent, "error", err)
		} else if ok {
			ready[m.LocalAgent] = append(ready[m.LocalAgent], m.ID)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for agent, ids := range ready {
		if s.busy[agent] || ctx.Err() != nil {
			continue // Wake follows the running one
		}
		s.busy[agent] = true
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for _, id := range ids {
				if ctx.Err() != nil {
					break
				}
				s.deliver(id)
			}
			s.mu.Lock()
			delete(s.busy, agent)
			s.mu.Unlock()
			s.Wake()
		}()
	}
}

// linked reports whether every invite m mentions is an active link, and the
// names of the peers.
func (s *Service) linked(m store.HeldMessage) (ok bool, names map[string]string, err error) {
	var p Payload
	if err := json.Unmarshal([]byte(m.Payload), &p); err != nil {
		return false, nil, err
	}
	names = map[string]string{}
	for _, t := range p.tokens() {
		i, err := s.o.Invites.Find(m.LocalAgent, t)
		if err != nil || i == nil || i.State != store.PeerLinkActive || i.Peer == nil || i.Peer.Ref == "" {
			return false, nil, err
		}
		names[t] = i.Peer.Ref
	}
	return true, names, nil
}

// take marks a message as being sent, with the peers' names in its text. From
// then on it is an ordinary message, so a retry does not need the invites.
func (s *Service) take(id string) (m store.HeldMessage, p Payload, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.o.Store.HeldMessage(id)
	if err != nil || row == nil || row.State != store.HeldWaiting {
		return m, p, false, err
	}
	m = *row
	ok, names, err := s.linked(m)
	if err != nil || !ok {
		return m, p, false, err
	}
	if err := json.Unmarshal([]byte(m.Payload), &p); err != nil {
		return m, p, false, err
	}
	p.rewrite(names)
	m.Payload, m.State, m.Error = encode(p), store.HeldSending, ""
	ok, err = s.o.Store.UpdateHeldMessage(m, store.HeldWaiting)
	return m, p, ok, err
}

func (s *Service) deliver(id string) {
	m, p, ok, err := s.take(id)
	if err != nil {
		slog.Error("held message could not be taken for delivery", "held_id", id, "error", err)
	}
	if err != nil || !ok {
		return
	}
	log := slog.With("held_id", m.ID, "endpoint", m.LocalAgent, "attempt", m.Attempt)
	log.Info("held message is linked and being sent", "waited", s.o.Now().Sub(time.UnixMilli(m.CreatedAt)).Round(time.Second))
	s.o.OnChange()
	if slug, quick := strings.CutPrefix(m.LocalAgent, paddlerPrefix); quick {
		// The inbox takes an ID once, so this is safe to repeat.
		_, err = s.o.QuickSend.QuickSendStaged(slug, m.ID, p.Text, p.Files, p.Session)
	} else {
		blocks := p.Blocks
		if blocks == nil {
			blocks = []agentadapter.PromptBlock{{Type: "text", Text: p.Text}}
		}
		// Like a typed prompt, it finishes even if the daemon is stopping.
		err = s.o.Prompt(context.Background(), m.LocalAgent, fmt.Sprintf("held-%s-%d", m.ID, m.Attempt), blocks)
	}
	if err != nil {
		log.Warn("held message was not sent", "error", err)
		m.State, m.Error, m.Attempt = store.HeldFailed, err.Error(), m.Attempt+1
	} else {
		log.Info("held message sent")
		m.State, m.Payload = store.HeldDone, "{}"
	}
	if _, err := s.o.Store.UpdateHeldMessage(m, store.HeldSending); err != nil {
		log.Error("held message result could not be stored", "state", m.State, "error", err)
	}
	s.o.OnChange()
}

// Hold stores a message for agent, a session or "paddler:<slug>", until its
// invites are redeemed. Holding the same ID again changes nothing.
func (s *Service) Hold(id, agent string, p Payload, uploads []orchestration.QuickSendAttachment) (Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if have, err := s.o.Store.HeldMessage(id); err != nil {
		return Info{}, err
	} else if have != nil {
		slog.Info("duplicate held message reconciled", "held_id", id, "endpoint", agent, "state", have.State)
		return s.info(*have)
	}
	tokens := p.tokens()
	if len(tokens) == 0 {
		return Info{}, errors.New("the message mentions no invited agent to wait for")
	}
	for _, t := range tokens {
		if err := s.known(agent, t); err != nil {
			return Info{}, err
		}
	}
	if len(uploads) > 0 {
		var err error
		if p.Files, err = s.o.QuickSend.StageQuickSend(id, uploads); err != nil {
			return Info{}, err
		}
	}
	m := store.HeldMessage{ID: id, LocalAgent: agent, Payload: encode(p), State: store.HeldWaiting, CreatedAt: s.o.Now().UnixMilli()}
	if added, err := s.o.Store.AddHeldMessage(m); err != nil || !added {
		if len(uploads) > 0 {
			s.o.QuickSend.UnstageQuickSend(id)
		}
		return Info{}, errors.Join(errors.New("the message could not be stored"), err)
	}
	slog.Info("message held for agent invites", "held_id", id, "endpoint", agent, "grants", tokens, "blocks", len(p.Blocks), "attachments", len(p.Files))
	s.Wake()
	s.o.OnChange()
	return s.info(m)
}

func (s *Service) known(agent, token string) error {
	i, err := s.o.Invites.Find(agent, token)
	if err == nil && i == nil {
		err = fmt.Errorf("@ad-hoc-peer:%s is not an invite to this agent", token)
	}
	return err
}

// List returns the messages that were not sent yet, oldest first.
func (s *Service) List() ([]Info, error) {
	rows, err := s.o.Store.HeldMessages()
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(rows))
	for _, m := range rows {
		i, err := s.info(m)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, nil
}

func (s *Service) info(m store.HeldMessage) (Info, error) {
	var p Payload
	if err := json.Unmarshal([]byte(m.Payload), &p); err != nil {
		return Info{}, fmt.Errorf("held message %s: %w", m.ID, err)
	}
	i := Info{ID: m.ID, State: m.State, Error: m.Error, Text: p.Text, Blocks: p.Blocks, Files: p.Files, CreatedAt: m.CreatedAt, Invites: []Invite{}}
	if slug, ok := strings.CutPrefix(m.LocalAgent, paddlerPrefix); ok {
		i.Slug = slug
	} else {
		i.SessionID = m.LocalAgent
	}
	for _, t := range p.tokens() {
		inv, err := s.o.Invites.Find(m.LocalAgent, t)
		if err != nil {
			return Info{}, err
		}
		if inv == nil {
			inv = &invites.Info{State: store.PeerLinkEnded, EndReason: store.PeerLinkExpired}
		}
		i.Invites = append(i.Invites, Invite{Token: t, Info: *inv})
	}
	return i, nil
}

var (
	errGone    = errors.New("the message was already sent or removed")
	errSending = errors.New("the message is being sent")
)

// open returns a message the user may still change. s.mu is held.
func (s *Service) open(id string) (store.HeldMessage, error) {
	m, err := s.o.Store.HeldMessage(id)
	switch {
	case err != nil:
		return store.HeldMessage{}, err
	case m == nil || m.State == store.HeldDone:
		return store.HeldMessage{}, errGone
	case m.State == store.HeldSending:
		return store.HeldMessage{}, errSending
	}
	return *m, nil
}

// Remove drops a message that was not sent.
func (s *Service) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.open(id)
	if err != nil {
		return err
	}
	from := m.State
	m.State, m.Payload = store.HeldDone, "{}"
	if ok, err := s.o.Store.UpdateHeldMessage(m, from); err != nil || !ok {
		return errors.Join(errGone, err)
	}
	if strings.HasPrefix(m.LocalAgent, paddlerPrefix) {
		s.o.QuickSend.UnstageQuickSend(id)
	}
	slog.Info("held message removed", "held_id", id, "endpoint", m.LocalAgent, "state", from)
	s.o.OnChange()
	return nil
}

// Resume has a message wait for the invite inviteID in place of the one token
// names, or with neither sends a failed one again.
func (s *Service) Resume(id, token, inviteID string) (Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.open(id)
	if err != nil {
		return Info{}, err
	}
	from := m.State
	if inviteID != "" {
		var p Payload
		if err := json.Unmarshal([]byte(m.Payload), &p); err != nil {
			return Info{}, err
		}
		if len(inviteID) < 8 || !slices.Contains(p.tokens(), token) {
			return Info{}, errors.New("the message does not wait for that invite")
		}
		if err := s.known(m.LocalAgent, inviteID); err != nil {
			return Info{}, err
		}
		p.rewrite(map[string]string{token: "@ad-hoc-peer:" + inviteID[:8]})
		m.Payload = encode(p)
	} else if from != store.HeldFailed {
		return Info{}, errors.New("the message did not fail")
	}
	m.State, m.Error = store.HeldWaiting, ""
	if ok, err := s.o.Store.UpdateHeldMessage(m, from); err != nil || !ok {
		return Info{}, errors.Join(errGone, err)
	}
	slog.Info("held message resumed", "held_id", id, "endpoint", m.LocalAgent, "from", from, "old_grant", token, "grant", inviteID)
	s.Wake()
	s.o.OnChange()
	return s.info(m)
}

func encode(p Payload) string {
	b, _ := json.Marshal(p)
	return string(b)
}
