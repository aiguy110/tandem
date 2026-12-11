package identity

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/store"
)

type ProposalRequest struct {
	Slug       string `json:"slug"`
	Home       string `json:"home"`
	IdentityMd string `json:"identityMd"`
	MemoryMd   string `json:"memoryMd"`
	Promote    bool   `json:"promote"`
	// ProposalID, when set, revises that pending proposal of the caller's
	// instead of creating a new one.
	ProposalID string `json:"proposalId"`
}

type ProposalResult struct {
	ProposalID string `json:"proposalId"`
	Status     string `json:"status"`
}

type Proposal struct {
	ID                string `json:"id"`
	ProposerSessionID string `json:"proposerSessionId"`
	ProposerName      string `json:"proposerName"`
	Promote           bool   `json:"promote"`
	Slug              string `json:"slug"`
	Home              string `json:"home"`
	IdentityMd        string `json:"identityMd"`
	MemoryMd          string `json:"memoryMd"`
	CreatedAt         string `json:"createdAt"`
}

func (s *Service) Propose(ctx context.Context, sessionID string, req ProposalRequest) (ProposalResult, error) {
	if s.opts.Sessions.Get(sessionID) == nil {
		return ProposalResult{}, errors.New("no such live session")
	}
	if req.Promote && s.opts.Sessions.SessionIdentity(sessionID) != nil {
		return ProposalResult{}, errors.New("session already belongs to an identity")
	}
	if err := validateSlug(req.Slug); err != nil {
		return ProposalResult{}, err
	}
	if _, err := Parse(req.Slug, req.IdentityMd); err != nil {
		return ProposalResult{}, err
	}
	if err := checkMemory("", req.MemoryMd); err != nil {
		return ProposalResult{}, err
	}
	if req.Home != "" {
		repo, err := canonicalRepo(ctx, req.Home)
		if err != nil {
			return ProposalResult{}, err
		}
		req.Home = repo
	}
	row, err := s.opts.Store.Identity(req.Slug)
	if err != nil {
		return ProposalResult{}, err
	}
	if row != nil {
		return ProposalResult{}, fmt.Errorf("identity %q is already registered", req.Slug)
	}
	if req.ProposalID != "" {
		ok, err := s.opts.Store.ReviseIdentityProposal(store.IdentityProposal{ID: req.ProposalID, ProposerSession: sessionID, Promote: req.Promote, Slug: req.Slug, Home: req.Home, IdentityMd: req.IdentityMd, MemoryMd: req.MemoryMd})
		if err != nil {
			return ProposalResult{}, err
		}
		if !ok {
			return ProposalResult{}, errors.New("no pending proposal with that id was made by this session; it may already be resolved")
		}
		slog.Info("identity proposal revised", "identity", req.Slug, "proposal_id", req.ProposalID, "session_id", sessionID)
		defer s.changed()
		return ProposalResult{ProposalID: req.ProposalID, Status: "pending"}, s.audit(req.Slug, sessionID, "revise", req.ProposalID)
	}
	id := rand.Text()
	if err := s.opts.Store.AddIdentityProposal(store.IdentityProposal{ID: id, ProposerSession: sessionID, Promote: req.Promote, Slug: req.Slug, Home: req.Home, IdentityMd: req.IdentityMd, MemoryMd: req.MemoryMd, Status: "pending"}); err != nil {
		return ProposalResult{}, err
	}
	defer s.changed()
	return ProposalResult{ProposalID: id, Status: "pending"}, s.audit(req.Slug, sessionID, "propose", id)
}

func (s *Service) Resolve(ctx context.Context, id string, approve bool, identityMd, memoryMd *string) error {
	p, err := s.opts.Store.IdentityProposal(id)
	if err != nil {
		return err
	}
	if p == nil {
		return errors.New("no such identity proposal")
	}
	// Different promote proposals from the same session also serialize even
	// if they propose different slugs.
	if p.Promote {
		defer s.gate("promote:" + p.ProposerSession)()
	}
	defer s.changed()
	defer s.gate(p.Slug)()
	p, err = s.opts.Store.IdentityProposal(id)
	if err != nil {
		return err
	}
	if p.Status != "pending" {
		return errors.New("identity proposal has already been resolved")
	}
	if !approve {
		if _, err := s.opts.Store.ResolveIdentityProposal(id, "denied", p.IdentityMd, p.MemoryMd); err != nil {
			return err
		}
		return s.audit(p.Slug, "user", "deny", p.ID)
	}
	if p.Promote {
		if s.opts.Sessions.Get(p.ProposerSession) == nil {
			return errors.New("the proposer session has closed and can no longer become a primary session")
		}
		if s.opts.Sessions.SessionIdentity(p.ProposerSession) != nil {
			return errors.New("the proposer session already belongs to an identity")
		}
	}
	if identityMd != nil {
		p.IdentityMd = *identityMd
	}
	if memoryMd != nil {
		p.MemoryMd = *memoryMd
	}
	h, err := s.homeFor(ctx, p.Home, p.Slug)
	if err != nil {
		return err
	}
	if err := s.writeDraft(ctx, h, p.IdentityMd, p.MemoryMd, p.ProposerSession, "approved proposal "+p.ID); err != nil {
		return err
	}
	if err := s.opts.Store.ApproveIdentityProposal(*p, h.dir); err != nil {
		return err
	}
	if p.Promote && s.opts.Sessions.Get(p.ProposerSession) == nil {
		// A browser close can remove the session from the registry before
		// CloseSession marks the record. Clear any pointer to that session.
		s.sessionClosed(p.ProposerSession)
	}
	slog.Info("identity proposal approved", "identity", p.Slug, "proposal_id", p.ID, "session_id", p.ProposerSession, "promote", p.Promote)
	return s.applyWake(p.Slug, p.IdentityMd)
}

const promotePrompt = `The user asked to make this session a standing Tandem identity. Read the tandem skill (~/.agents/skills/tandem) first if you have not. Draft a role that can continue this work in fresh sessions. Use the tandem-identities MCP tool identities_propose with promote: true, a short stable slug, complete identityMd text (YAML frontmatter enclosed in --- lines followed by the charter), and memoryMd containing only durable context and what future sessions need to know. If the role should wake on a schedule or on events, declare them in the frontmatter's wake: block; they go live on approval. Omit home to keep it in home-base, or pass an absolute repository path for a project-specific role. The human reviews the draft in the approvals rail; when they ask for changes, call identities_propose again with the returned proposalId instead of asking them to edit it. Do not write the files directly or request approval with other tools.`

func (s *Service) Promote(ctx context.Context, sessionID string) error {
	agent := s.opts.Sessions.Get(sessionID)
	if agent == nil {
		return errors.New("no such live session")
	}
	if s.opts.Sessions.SessionIdentity(sessionID) != nil {
		return errors.New("session already belongs to an identity")
	}
	_, err := agent.EnqueuePrompt(context.WithoutCancel(ctx), []agentadapter.PromptBlock{{Type: "text", Text: promotePrompt}})
	return err
}

func (s *Service) proposals() ([]Proposal, error) {
	rows, err := s.opts.Store.PendingIdentityProposals()
	if err != nil {
		return nil, err
	}
	out := make([]Proposal, 0, len(rows))
	for _, row := range rows {
		name := row.ProposerSession
		if rec, err := s.opts.Store.Session(row.ProposerSession); err == nil && rec != nil {
			name = rec.Name
		}
		out = append(out, Proposal{ID: row.ID, ProposerSessionID: row.ProposerSession, ProposerName: name, Promote: row.Promote, Slug: row.Slug, Home: row.Home, IdentityMd: row.IdentityMd, MemoryMd: row.MemoryMd, CreatedAt: formatTime(row.CreatedAt)})
	}
	return out, nil
}
