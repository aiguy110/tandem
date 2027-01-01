package paddler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

type Files struct {
	Slug      string `json:"slug"`
	PaddlerMd string `json:"paddlerMd"`
	MemoryMd  string `json:"memoryMd"`
}

//ts:name PaddlerCommit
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

func (s *Service) Update(ctx context.Context, slug string, paddlerMd, memoryMd *string) error {
	if err := validateSlug(slug); err != nil {
		return err
	}
	defer s.changed()
	defer s.gate(slug)()
	row, err := s.lookup(slug)
	if err != nil {
		return err
	}
	return s.update(ctx, row.Home, paddlerMd, memoryMd, "update")
}

func (s *Service) update(ctx context.Context, path string, paddlerMd, memoryMd *string, action string) error {
	h, err := s.existingHome(ctx, path)
	if err != nil {
		return err
	}
	if err := s.saveUpdate(ctx, h, paddlerMd, memoryMd, nil, action); err != nil {
		return err
	}
	if paddlerMd == nil {
		return nil
	}
	return s.applyWake(h.slug, *paddlerMd)
}

// saveUpdate shares the file and audit path between direct edits and approved
// proposals. If supplied, base must still match when the repository is locked.
func (s *Service) saveUpdate(ctx context.Context, h home, paddlerMd, memoryMd, base *string, action string) error {
	if paddlerMd == nil && memoryMd == nil {
		return errors.New("no paddler files to update")
	}
	if paddlerMd != nil {
		if _, err := Parse(h.slug, *paddlerMd); err != nil {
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
	if err := h.write(ctx, action, "user", "", paddlerMd, memoryMd, base); err != nil {
		return err
	}
	return s.audit(h.slug, "user", action, "")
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
	return s.applyWake(slug, f.PaddlerMd)
}

type MemoryResult struct {
	OK    bool `json:"ok"`
	Bytes int  `json:"bytes"`
	Limit int  `json:"limit"`
}

// sessionHome returns the home of the paddler a live session belongs to.
func (s *Service) sessionHome(ctx context.Context, sessionID string) (home, error) {
	if s.opts.Sessions.Get(sessionID) == nil {
		return home{}, errors.New("not a paddler session")
	}
	ident := s.opts.Sessions.SessionPaddler(sessionID)
	if ident == nil {
		return home{}, errors.New("not a paddler session")
	}
	row, err := s.lookup(ident.Slug)
	if err != nil {
		return home{}, err
	}
	return s.existingHome(ctx, row.Home)
}

func (s *Service) memory(ctx context.Context, sessionID, op, text, replacement, reason string) (MemoryResult, error) {
	if strings.TrimSpace(reason) == "" {
		return MemoryResult{}, errors.New("a memory change requires a reason")
	}
	h, err := s.sessionHome(ctx, sessionID)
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
	if err := h.write(ctx, op, sessionID, reason, nil, &next, nil); err != nil {
		return MemoryResult{}, err
	}
	return MemoryResult{OK: true, Bytes: len(next), Limit: MemoryLimit}, s.audit(h.slug, sessionID, op, reason)
}

// NoteResult answers note_write, and note_read of one note (Content set).
type NoteResult struct {
	OK      bool    `json:"ok,omitempty"`
	Path    string  `json:"path"`
	Content *string `json:"content,omitempty"`
	Bytes   int     `json:"bytes"`
	Deleted bool    `json:"deleted,omitempty"`
}

// NoteList answers note_read without a path.
type NoteList struct {
	Notes []string `json:"notes"`
}

func (s *Service) noteRead(ctx context.Context, sessionID, name string) (any, error) {
	h, err := s.sessionHome(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer h.lock()()
	if name == "" {
		notes, err := h.notes()
		return NoteList{Notes: notes}, err
	}
	name, path, err := h.notePath(name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("note %s does not exist", name)
	} else if err != nil {
		return nil, err
	}
	text := string(data)
	return NoteResult{Path: notesDir + "/" + name, Content: &text, Bytes: len(data)}, nil
}

// noteWrite replaces a note's whole content; empty content deletes it.
func (s *Service) noteWrite(ctx context.Context, sessionID, name, content, reason string) (NoteResult, error) {
	if strings.TrimSpace(reason) == "" {
		return NoteResult{}, errors.New("a note change requires a reason")
	}
	if len(content) > NoteLimit {
		return NoteResult{}, fmt.Errorf("note is %d bytes (limit %d); split it into several notes", len(content), NoteLimit)
	}
	h, err := s.sessionHome(ctx, sessionID)
	if err != nil {
		return NoteResult{}, err
	}
	defer h.lock()()
	name, path, err := h.notePath(name)
	if err != nil {
		return NoteResult{}, err
	}
	var text *string
	action := "note_write"
	if content != "" {
		text = &content
	} else {
		action = "note_delete"
	}
	changed, err := h.writeNote(ctx, action, sessionID, reason, path, text)
	if err != nil {
		return NoteResult{}, fmt.Errorf("note %s: %w", name, err)
	}
	result := NoteResult{OK: true, Path: notesDir + "/" + name, Bytes: len(content), Deleted: text == nil}
	if !changed {
		return result, nil
	}
	s.changed()
	return result, s.audit(h.slug, sessionID, action, name+": "+reason)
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
