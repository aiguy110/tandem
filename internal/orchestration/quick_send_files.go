package orchestration

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
)

// QuickSendAttachment is a file the user attached to a quick send.
type QuickSendAttachment struct {
	Name     string
	MIMEType string
	Data     []byte
}

// quickSendFile describes one staged attachment in a quick-send payload; its
// bytes live in the item's staging directory under its index.
type quickSendFile struct {
	Name     string `json:"name"`
	MIMEType string `json:"mimeType,omitempty"`
	Size     int    `json:"size"`
}

// staleStagingAge is how old an unadmitted staging directory must be before
// the startup sweep removes it.
const staleStagingAge = time.Hour

// stagedPrompt is an item's attachments materialized for one session, kept
// so a retried delivery to that session does not upload them again.
type stagedPrompt struct {
	sessionID string
	blocks    []agentadapter.PromptBlock
}

func (s *Service) stagingDir(id string) string {
	return filepath.Join(s.opts.QuickSendDir, id)
}

// stageQuickSend writes files into the item's staging directory. created is
// false when the directory already existed: a resend of an item whose files
// are already staged.
func (s *Service) stageQuickSend(id string, files []QuickSendAttachment) (created bool, err error) {
	if s.opts.QuickSendDir == "" {
		return false, errors.New("quick-send attachments are not supported on this host")
	}
	if err := os.MkdirAll(s.opts.QuickSendDir, 0o700); err != nil {
		return false, fmt.Errorf("create quick-send staging: %w", err)
	}
	tmp, err := os.MkdirTemp(s.opts.QuickSendDir, ".tmp-"+id+"-")
	if err != nil {
		return false, fmt.Errorf("create quick-send staging: %w", err)
	}
	for i, f := range files {
		if err := os.WriteFile(filepath.Join(tmp, strconv.Itoa(i)), f.Data, 0o600); err != nil {
			_ = os.RemoveAll(tmp)
			return false, fmt.Errorf("stage quick-send attachment: %w", err)
		}
	}
	if err := os.Rename(tmp, s.stagingDir(id)); err != nil {
		_ = os.RemoveAll(tmp)
		if _, statErr := os.Stat(s.stagingDir(id)); statErr == nil {
			return false, nil
		}
		return false, fmt.Errorf("stage quick-send attachments: %w", err)
	}
	return true, nil
}

// removeStaging drops an item's staged files and any cached materialization.
func (s *Service) removeStaging(id string) {
	s.mu.Lock()
	delete(s.staged, id)
	s.mu.Unlock()
	if s.opts.QuickSendDir == "" {
		return
	}
	if err := os.RemoveAll(s.stagingDir(id)); err != nil {
		slog.Warn("quick-send staging not removed", "event_id", id, "error", err)
	}
}

// quickSendBlocks turns an item's staged attachments into prompt blocks for
// sess: images become prompt assets when the session takes images, everything
// else (and images it cannot take) is saved into its workspace and named in
// a note, as the prompt bar does.
func (s *Service) quickSendBlocks(id, sessionID string, imageSupport bool, files []quickSendFile) ([]agentadapter.PromptBlock, error) {
	s.mu.Lock()
	if cached, ok := s.staged[id]; ok && cached.sessionID == sessionID {
		s.mu.Unlock()
		return cached.blocks, nil
	}
	s.mu.Unlock()
	if s.opts.SaveUpload == nil {
		return nil, errors.New("quick-send attachments are not supported on this host")
	}
	keepImages := false
	if imageSupport && s.opts.HasUploadDirectory != nil {
		configured, err := s.opts.HasUploadDirectory(sessionID)
		if err != nil {
			return nil, fmt.Errorf("check upload directory: %w", err)
		}
		keepImages = configured
	}
	var blocks []agentadapter.PromptBlock
	var paths []string
	images := 0
	for i, f := range files {
		data, err := os.ReadFile(filepath.Join(s.stagingDir(id), strconv.Itoa(i)))
		if err != nil {
			return nil, fmt.Errorf("read staged attachment %q: %w", f.Name, err)
		}
		asImage := imageSupport && s.opts.PutAsset != nil && assets.IsPromptImageMIME(f.MIMEType)
		if asImage {
			stored, err := s.opts.PutAsset(sessionID, data, f.MIMEType)
			if err != nil {
				slog.Warn("quick-send image not stored as an asset; saving it as a file", "event_id", id, "session_id", sessionID, "name", f.Name, "error", err)
				asImage = false
			} else {
				images++
				blocks = append(blocks, agentadapter.PromptBlock{Type: "image", AssetID: stored.AssetID, MIMEType: stored.MIMEType, Name: f.Name})
			}
		}
		if !asImage || keepImages {
			path, err := s.opts.SaveUpload(sessionID, f.Name, data)
			if err != nil {
				return nil, fmt.Errorf("save attachment %q: %w", f.Name, err)
			}
			paths = append(paths, path)
		}
	}
	if len(paths) > 0 {
		blocks = append(blocks, agentadapter.PromptBlock{Type: "text", Text: "\n\nTandem uploaded these files into your workspace: " + strings.Join(paths, ", ") +
			". Read or use them as needed. If you configure a dedicated upload directory, add it to .gitignore unless the user asks to commit uploaded files."})
	}
	slog.Info("quick-send attachments materialized", "event_id", id, "session_id", sessionID, "files", len(files), "images", images, "uploads", len(paths))
	s.mu.Lock()
	s.staged[id] = stagedPrompt{sessionID: sessionID, blocks: blocks}
	s.mu.Unlock()
	return blocks, nil
}

// sweepQuickSendStaging removes staged files no pending quick send owns:
// items settled while the daemon was down or discarded without delivery, and
// staging abandoned before admission.
func (s *Service) sweepQuickSendStaging() {
	if s.opts.QuickSendDir == "" {
		return
	}
	entries, err := os.ReadDir(s.opts.QuickSendDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("quick-send staging sweep failed", "error", err)
		}
		return
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".tmp-") {
			if young(e, s.opts.Now()) {
				continue
			}
		} else {
			state, err := s.opts.Store.QuickSendState(name)
			if err != nil {
				slog.Warn("quick-send staging state lookup failed", "event_id", name, "error", err)
				continue
			}
			if state == "pending" || (state == "" && young(e, s.opts.Now())) {
				// An unknown id may be a send staged but not yet admitted.
				continue
			}
		}
		if err := os.RemoveAll(filepath.Join(s.opts.QuickSendDir, name)); err != nil {
			slog.Warn("quick-send staging not removed", "entry", name, "error", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.Info("quick-send staging swept", "removed", removed)
	}
}

// young reports whether a staging entry is too recent to sweep (or its age
// is unknown).
func young(e os.DirEntry, now time.Time) bool {
	info, err := e.Info()
	return err != nil || now.Sub(info.ModTime()) < staleStagingAge
}
