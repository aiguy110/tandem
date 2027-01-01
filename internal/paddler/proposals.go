package paddler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

type ProposalRequest struct {
	Slug      string `json:"slug"`
	Home      string `json:"home"`
	PaddlerMd string `json:"paddlerMd"`
	MemoryMd  string `json:"memoryMd"`
	Promote   bool   `json:"promote"`
	// ProposalID, when set, revises that pending proposal of the caller's
	// instead of creating a new one.
	ProposalID string `json:"proposalId"`
}

type ProposalResult struct {
	ProposalID string `json:"proposalId"`
	Status     string `json:"status"`
}

//ts:name PaddlerProposal
type Proposal struct {
	ID                string  `json:"id"`
	ProposerSessionID string  `json:"proposerSessionId"`
	ProposerName      string  `json:"proposerName"`
	Promote           bool    `json:"promote"`
	Slug              string  `json:"slug"`
	Home              string  `json:"home"` // "" = home-base, else a repo's absolute path
	PaddlerMd         string  `json:"paddlerMd"`
	MemoryMd          string  `json:"memoryMd"`
	BasePaddlerMd     *string `json:"basePaddlerMd,omitempty"`
	CreatedAt         string  `json:"createdAt"`
}

func (s *Service) Propose(ctx context.Context, sessionID string, req ProposalRequest) (ProposalResult, error) {
	if err := validateSlug(req.Slug); err != nil {
		return ProposalResult{}, err
	}
	if _, err := Parse(req.Slug, req.PaddlerMd); err != nil {
		return ProposalResult{}, err
	}
	var previous *store.PaddlerProposal
	if req.ProposalID != "" {
		defer s.gate("proposal:" + req.ProposalID)()
		var err error
		previous, err = s.opts.Store.PaddlerProposal(req.ProposalID)
		if err != nil {
			return ProposalResult{}, err
		}
		if previous == nil || previous.ProposerSession != sessionID || previous.Status != "pending" {
			return ProposalResult{}, errors.New("no pending proposal with that id was made by this session; it may already be resolved")
		}
	}
	changed := false
	defer func() {
		if changed {
			s.changed()
		}
	}()
	defer s.gate(req.Slug)()
	if s.opts.Sessions.Get(sessionID) == nil {
		return ProposalResult{}, errors.New("no such live session")
	}
	ident := s.opts.Sessions.SessionPaddler(sessionID)
	if req.Promote && ident != nil {
		return ProposalResult{}, errors.New("session already belongs to a paddler")
	}
	row, err := s.opts.Store.Paddler(req.Slug)
	if err != nil {
		return ProposalResult{}, err
	}
	self := row != nil
	if self && (ident == nil || ident.Slug != req.Slug || row.Status == archived) {
		return ProposalResult{}, fmt.Errorf("cannot propose a revision to paddler %q: only its own sessions may revise a registered, non-archived paddler", req.Slug)
	}
	if previous != nil && (self != (previous.BasePaddlerMd != nil) || (self && previous.Slug != req.Slug)) {
		return ProposalResult{}, errors.New("a pending proposal cannot change between creation and self-revision or change its self-revision target")
	}
	p := store.PaddlerProposal{ID: req.ProposalID, ProposerSession: sessionID, Promote: req.Promote, Slug: req.Slug,
		Home: req.Home, PaddlerMd: req.PaddlerMd, MemoryMd: req.MemoryMd, Status: "pending"}
	if self {
		if req.Home != "" || req.MemoryMd != "" {
			return ProposalResult{}, errors.New("a self-revision may only replace paddler.md; omit home and memoryMd")
		}
		h, err := s.existingHome(ctx, row.Home)
		if err != nil {
			return ProposalResult{}, err
		}
		unlock := h.lock()
		current, err := h.manifest()
		unlock()
		if err != nil {
			return ProposalResult{}, err
		}
		if previous != nil && current != *previous.BasePaddlerMd {
			return ProposalResult{}, errStaleProposalBase
		}
		p.BasePaddlerMd = &current
		if h.repo != s.opts.HomeBaseDir {
			p.Home = h.repo
		}
	} else {
		if err := checkMemory("", req.MemoryMd); err != nil {
			return ProposalResult{}, err
		}
		if req.Home != "" {
			repo, err := canonicalRepo(ctx, req.Home)
			if err != nil {
				return ProposalResult{}, err
			}
			p.Home = repo
		}
	}
	action := "propose"
	if previous != nil {
		action = "revise"
		p.CreatedAt = previous.CreatedAt
		ok, err := s.opts.Store.RevisePaddlerProposal(p)
		if err != nil {
			return ProposalResult{}, err
		}
		if !ok {
			return ProposalResult{}, errors.New("no pending proposal with that id was made by this session; it may already be resolved")
		}
	} else {
		p.ID = rand.Text()
		if err := s.opts.Store.AddPaddlerProposal(p); err != nil {
			return ProposalResult{}, err
		}
	}
	changed = true
	if s.opts.ProposalRaised != nil {
		s.opts.ProposalRaised(p)
	}
	return ProposalResult{ProposalID: p.ID, Status: "pending"}, s.audit(req.Slug, sessionID, action, p.ID)
}

func (s *Service) Resolve(ctx context.Context, id string, approve bool, paddlerMd, memoryMd *string) error {
	defer s.gate("proposal:" + id)()
	p, err := s.opts.Store.PaddlerProposal(id)
	if err != nil {
		return err
	}
	if p == nil {
		return errors.New("no such paddler proposal")
	}
	// Different promote proposals from the same session also serialize even
	// if they propose different slugs.
	if p.Promote {
		defer s.gate("promote:" + p.ProposerSession)()
	}
	defer s.changed()
	slug := p.Slug
	defer s.gate(slug)()
	p, err = s.opts.Store.PaddlerProposal(id)
	if err != nil {
		return err
	}
	if p == nil || p.Status != "pending" {
		return errors.New("paddler proposal has already been resolved")
	}
	if p.Slug != slug {
		return errors.New("the paddler was renamed; review the proposal again")
	}
	// The proposer's paddler as it was when it proposed: approving a promote
	// proposal makes the session the new paddler's.
	decision := orchestration.ProposalDecision{Proposal: orchestration.ProposalPaddler, ID: p.ID, Name: p.Slug, Approved: approve, ProposerSession: p.ProposerSession}
	if p.BasePaddlerMd != nil {
		decision.ProposerPaddler = p.Slug
	} else if ident := s.opts.Sessions.SessionPaddler(p.ProposerSession); ident != nil {
		decision.ProposerPaddler = ident.Slug
	}
	if !approve {
		if _, err := s.opts.Store.ResolvePaddlerProposal(id, "denied", p.PaddlerMd, p.MemoryMd); err != nil {
			return err
		}
		s.proposalDecided(decision)
		return s.audit(p.Slug, "user", "deny", p.ID)
	}
	if p.BasePaddlerMd != nil {
		if memoryMd != nil {
			return errors.New("a self-revision cannot change MEMORY.md")
		}
		// The review dialog sends the text it displayed, not an edit. A
		// concurrent revision of the draft must get a fresh review.
		if paddlerMd != nil && *paddlerMd != p.PaddlerMd {
			return errors.New("the proposed paddler.md changed during review; review the latest revision")
		}
		row, err := s.lookup(p.Slug)
		if err != nil {
			return err
		}
		h, err := s.existingHome(ctx, row.Home)
		if err != nil {
			return err
		}
		if err := s.saveUpdate(ctx, h, &p.PaddlerMd, nil, p.BasePaddlerMd, "update"); err != nil {
			return err
		}
		if err := s.opts.Store.ApprovePaddlerProposal(*p, h.dir); err != nil {
			return err
		}
		s.proposalDecided(decision)
		slog.Info("paddler self-revision approved", "paddler", p.Slug, "proposal_id", p.ID, "session_id", p.ProposerSession)
		return s.applyWake(p.Slug, p.PaddlerMd)
	}
	if p.Promote {
		if s.opts.Sessions.Get(p.ProposerSession) == nil {
			return errors.New("the proposer session has closed and can no longer become a primary session")
		}
		if s.opts.Sessions.SessionPaddler(p.ProposerSession) != nil {
			return errors.New("the proposer session already belongs to a paddler")
		}
	}
	if paddlerMd != nil {
		p.PaddlerMd = *paddlerMd
	}
	if memoryMd != nil {
		p.MemoryMd = *memoryMd
	}
	h, err := s.homeFor(ctx, p.Home, p.Slug)
	if err != nil {
		return err
	}
	if err := s.writeDraft(ctx, h, p.PaddlerMd, p.MemoryMd, p.ProposerSession, "approved proposal "+p.ID); err != nil {
		return err
	}
	if err := s.opts.Store.ApprovePaddlerProposal(*p, h.dir); err != nil {
		return err
	}
	s.proposalDecided(decision)
	if p.Promote && s.opts.Sessions.Get(p.ProposerSession) == nil {
		// A browser close can remove the session from the registry before
		// CloseSession marks the record. Clear any pointer to that session.
		s.sessionClosed(p.ProposerSession)
	}
	slog.Info("paddler proposal approved", "paddler", p.Slug, "proposal_id", p.ID, "session_id", p.ProposerSession, "promote", p.Promote)
	return s.applyWake(p.Slug, p.PaddlerMd)
}

func (s *Service) proposalDecided(d orchestration.ProposalDecision) {
	if s.opts.ProposalDecided != nil {
		s.opts.ProposalDecided(d)
	}
}

const promotePrompt = `The user asked to make this session a standing Tandem paddler. Read the tandem skill (~/.agents/skills/tandem) first if you have not. Draft a role that can continue this work in fresh sessions. Use the tandem-paddlers MCP tool paddlers_propose with promote: true, a short stable slug, complete paddlerMd text (YAML frontmatter enclosed in --- lines followed by the charter), and memoryMd containing only durable context and what future sessions need to know. If the role should wake on a schedule or on events, declare them in the frontmatter's wake: block; they go live on approval. Omit home to keep it in home-base, or pass an absolute repository path for a project-specific role. The human reviews the draft in the approvals rail; when they ask for changes, call paddlers_propose again with the returned proposalId instead of asking them to edit it. Do not write the files directly or request approval with other tools.`

func (s *Service) Promote(ctx context.Context, sessionID string) error {
	agent := s.opts.Sessions.Get(sessionID)
	if agent == nil {
		return errors.New("no such live session")
	}
	if s.opts.Sessions.SessionPaddler(sessionID) != nil {
		return errors.New("session already belongs to a paddler")
	}
	_, err := agent.EnqueuePrompt(context.WithoutCancel(ctx), []agentadapter.PromptBlock{{Type: "text", Text: promotePrompt}})
	return err
}

func (s *Service) proposals() ([]Proposal, error) {
	rows, err := s.opts.Store.PendingPaddlerProposals()
	if err != nil {
		return nil, err
	}
	out := make([]Proposal, 0, len(rows))
	for _, row := range rows {
		name := row.ProposerSession
		if rec, err := s.opts.Store.Session(row.ProposerSession); err == nil && rec != nil {
			name = rec.Name
		}
		out = append(out, Proposal{ID: row.ID, ProposerSessionID: row.ProposerSession, ProposerName: name, Promote: row.Promote, Slug: row.Slug, Home: row.Home, PaddlerMd: row.PaddlerMd, MemoryMd: row.MemoryMd, BasePaddlerMd: row.BasePaddlerMd, CreatedAt: formatTime(row.CreatedAt)})
	}
	return out, nil
}
