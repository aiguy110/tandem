package messaging

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/session"
)

// Files a person attaches in a channel wait in FilesDir/<envelope id>/<index>
// until the paddler's session takes the message.

// File is a file a person attached to a message.
type File struct {
	Name, MIMEType string
	Data           []byte
}

// Attachment describes one attached file in an envelope.
type Attachment struct {
	Name     string `json:"name"`
	MIMEType string `json:"mimeType,omitempty"`
	Size     int    `json:"size"`
	// AssetID is set in the receiving session's transcript for an image it
	// got as a prompt image.
	AssetID string `json:"assetId,omitempty"`
}

func (s *Service) filesDir(id string) string { return filepath.Join(s.opts.FilesDir, id) }

func (s *Service) stageFiles(id string, files []File) ([]Attachment, error) {
	if s.opts.FilesDir == "" || s.opts.Files == nil {
		return nil, errors.New("attachments are not supported on this host")
	}
	dir := s.filesDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create attachment staging: %w", err)
	}
	out := make([]Attachment, len(files))
	for i, f := range files {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), f.Data, 0o600); err != nil {
			s.dropFiles(id)
			return nil, fmt.Errorf("stage attachment: %w", err)
		}
		out[i] = Attachment{Name: f.Name, MIMEType: f.MIMEType, Size: len(f.Data)}
	}
	return out, nil
}

func (s *Service) dropFiles(id string) {
	s.opts.Files.Forget(id)
	if err := os.RemoveAll(s.filesDir(id)); err != nil {
		slog.Warn("message attachments not removed", "envelope_id", id, "error", err)
	}
}

// withFiles returns the prompt blocks for env's attachments and env as the
// session's transcript shows it. Files that can't be delivered must not take
// the person's words with them, so the agent is told instead.
func (s *Service) withFiles(env Envelope, sess *session.Session) ([]agentadapter.PromptBlock, Envelope) {
	files := make([]promptfiles.File, len(env.Attachments))
	for i, a := range env.Attachments {
		files[i] = promptfiles.File{Name: a.Name, MIMEType: a.MIMEType, Path: filepath.Join(s.filesDir(env.ID), strconv.Itoa(i))}
	}
	res, err := s.opts.Files.Prepare(env.ID, sess.ID, sess.Capabilities().Image, files)
	if err != nil {
		slog.Warn("message attachments not delivered", "envelope_id", env.ID, "session_id", sess.ID, "files", len(files), "error", err)
		return []agentadapter.PromptBlock{{Type: "text", Text: "\n\nTandem could not deliver the attached files. Tell the sender, and ask them to send the files again if you need them."}}, env
	}
	shown := make([]Attachment, len(env.Attachments))
	copy(shown, env.Attachments)
	for i := range shown {
		shown[i].AssetID = res.Assets[i]
	}
	env.Attachments = shown
	return res.Blocks, env
}

func attachmentNames(list []Attachment) string {
	names := make([]string, len(list))
	for i, a := range list {
		names[i] = cleanLabel(a.Name)
	}
	return strings.Join(names, ", ")
}

// sweepFiles removes files whose message is no longer waiting: it settled
// while the daemon was stopping, or was discarded. Call it before anything
// can stage new ones.
func (s *Service) sweepFiles() {
	if s.opts.FilesDir == "" {
		return
	}
	entries, err := os.ReadDir(s.opts.FilesDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("message attachment sweep failed", "error", err)
		}
		return
	}
	removed := 0
	for _, e := range entries {
		state, err := s.st.PaddlerInboxState(messageReceived, e.Name())
		if err != nil {
			slog.Warn("message attachment state lookup failed", "envelope_id", e.Name(), "error", err)
			continue
		}
		if state == "pending" || state == "claimed" {
			continue
		}
		s.dropFiles(e.Name())
		removed++
	}
	if removed > 0 {
		slog.Info("message attachments swept", "removed", removed)
	}
}
