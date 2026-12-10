package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type Files struct {
	Slug       string `json:"slug"`
	IdentityMd string `json:"identityMd"`
	MemoryMd   string `json:"memoryMd"`
}

type Commit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	At      string `json:"at"`
}

func (s *Service) Files(ctx context.Context, slug string) (Files, error) {
	row, err := s.lookup(slug)
	if err != nil {
		return Files{}, err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return Files{}, err
	}
	defer h.lock()()
	return h.files()
}

func (s *Service) Update(ctx context.Context, slug string, identityMd, memoryMd *string) error {
	if err := validateSlug(slug); err != nil {
		return err
	}
	defer s.changed()
	defer s.gate(slug)()
	row, err := s.lookup(slug)
	if err != nil {
		return err
	}
	return s.update(ctx, row.Home, identityMd, memoryMd, "update")
}

func (s *Service) update(ctx context.Context, path string, identityMd, memoryMd *string, action string) error {
	if identityMd == nil && memoryMd == nil {
		return errors.New("no identity files to update")
	}
	h, err := s.existingHome(ctx, path)
	if err != nil {
		return err
	}
	if identityMd != nil {
		if _, err := Parse(h.slug, *identityMd); err != nil {
			return err
		}
	}
	defer h.lock()()
	if memoryMd != nil {
		if err := h.checkPath(); err != nil {
			return err
		}
		memory, err := h.memory()
		if err != nil {
			return err
		}
		if err := checkMemory(memory, *memoryMd); err != nil {
			return err
		}
	}
	if err := h.write(ctx, action, "user", "", identityMd, memoryMd); err != nil {
		return err
	}
	if err := s.audit(h.slug, "user", action, ""); err != nil {
		return err
	}
	if identityMd == nil {
		return nil
	}
	return s.applyWake(h.slug, *identityMd)
}

func (s *Service) History(ctx context.Context, slug string) ([]Commit, error) {
	row, err := s.lookup(slug)
	if err != nil {
		return nil, err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return nil, err
	}
	defer h.lock()()
	return h.history(ctx)
}

func (s *Service) Revert(ctx context.Context, slug, sha string) error {
	if err := validateSlug(slug); err != nil {
		return err
	}
	defer s.changed()
	defer s.gate(slug)()
	row, err := s.lookup(slug)
	if err != nil {
		return err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return err
	}
	defer h.lock()()
	if err := h.revert(ctx, sha); err != nil {
		return err
	}
	if err := s.audit(slug, "user", "revert", sha); err != nil {
		return err
	}
	f, err := h.files()
	if err != nil {
		return err
	}
	return s.applyWake(slug, f.IdentityMd)
}

type MemoryResult struct {
	OK    bool `json:"ok"`
	Bytes int  `json:"bytes"`
	Limit int  `json:"limit"`
}

func (s *Service) memory(ctx context.Context, sessionID, op, text, replacement, reason string) (MemoryResult, error) {
	if s.opts.Sessions.Get(sessionID) == nil {
		return MemoryResult{}, errors.New("not an identity session")
	}
	ident := s.opts.Sessions.SessionIdentity(sessionID)
	if ident == nil {
		return MemoryResult{}, errors.New("not an identity session")
	}
	if strings.TrimSpace(reason) == "" {
		return MemoryResult{}, errors.New("a memory change requires a reason")
	}
	row, err := s.lookup(ident.Slug)
	if err != nil {
		return MemoryResult{}, err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return MemoryResult{}, err
	}
	defer s.changed()
	defer h.lock()()
	if err := h.checkPath(); err != nil {
		return MemoryResult{}, err
	}
	memory, err := h.memory()
	if err != nil {
		return MemoryResult{}, err
	}
	next, err := editMemory(memory, op, text, replacement)
	if err != nil {
		return MemoryResult{}, err
	}
	if err := checkMemory(memory, next); err != nil {
		return MemoryResult{}, err
	}
	if err := h.write(ctx, op, sessionID, reason, nil, &next); err != nil {
		return MemoryResult{}, err
	}
	return MemoryResult{OK: true, Bytes: len(next), Limit: MemoryLimit}, s.audit(ident.Slug, sessionID, op, reason)
}

func editMemory(current, op, text, replacement string) (string, error) {
	if text == "" {
		return "", errors.New("memory text must not be empty")
	}
	switch op {
	case "memory_add":
		if strings.TrimSpace(text) == "" {
			return "", errors.New("memory text must not be blank")
		}
		prefix := strings.TrimRight(current, "\n")
		if prefix == "" {
			return text + "\n", nil
		}
		return prefix + "\n\n" + text + "\n", nil
	case "memory_patch", "memory_remove":
		// Count overlapping matches as ambiguous as well (e.g. `aa` in `aaa`).
		start := strings.Index(current, text)
		if start < 0 || strings.Contains(current[start+1:], text) {
			return "", errors.New("memory text must match exactly once in the current MEMORY.md")
		}
		return current[:start] + replacement + current[start+len(text):], nil
	default:
		return "", fmt.Errorf("unknown memory action %q", op)
	}
}
