package orchestration

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/store"
)

// QuickSendAttachment is a file the user attached to a quick send. Its bytes
// arrived beforehand with WriteQuickSendUpload under UploadID.
type QuickSendAttachment struct {
	Name     string
	MIMEType string
	UploadID string
}

// MaxQuickSendFileBytes caps one attached file, as the prompt bar caps an
// upload; video is the expected large case.
const MaxQuickSendFileBytes = 1000 << 20

var quickSendUploadIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// NewQuickSendUploadID returns an unguessable id for WriteQuickSendUpload.
func NewQuickSendUploadID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// uploadPath is where an upload waits for its quick send. The ".tmp-" prefix
// lets the startup sweep drop uploads no send claimed.
func (s *Service) uploadPath(uploadID string) string {
	return filepath.Join(s.opts.QuickSendDir, ".tmp-upload-"+uploadID)
}

// WriteQuickSendUpload appends r to upload uploadID at offset and returns its
// size. Offset 0 creates the upload; a later offset must equal the size so
// far, so a host relaying a file in chunks cannot leave a gap.
func (s *Service) WriteQuickSendUpload(uploadID string, offset int64, r io.Reader) (size int64, err error) {
	if !quickSendUploadIDPattern.MatchString(uploadID) {
		return 0, errors.New("upload id must be 16-128 letters, digits, - or _")
	}
	if s.opts.QuickSendDir == "" {
		return 0, errors.New("quick-send attachments are not supported on this host")
	}
	if offset < 0 || offset > MaxQuickSendFileBytes {
		return 0, fmt.Errorf("invalid upload offset %d", offset)
	}
	if err := os.MkdirAll(s.opts.QuickSendDir, 0o700); err != nil {
		return 0, fmt.Errorf("create quick-send staging: %w", err)
	}
	path := s.uploadPath(uploadID)
	flags := os.O_WRONLY | os.O_APPEND
	if offset == 0 {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open quick-send upload: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("write quick-send upload: %w", closeErr)
		}
		if err != nil {
			_ = os.Remove(path)
			slog.Warn("quick-send upload dropped", "upload_id", uploadID, "offset", offset, "error", err)
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat quick-send upload: %w", err)
	}
	if info.Size() != offset {
		return 0, fmt.Errorf("upload %s has %d bytes, not %d", uploadID, info.Size(), offset)
	}
	n, err := io.Copy(f, io.LimitReader(r, MaxQuickSendFileBytes-offset+1))
	if err != nil {
		return 0, fmt.Errorf("write quick-send upload: %w", err)
	}
	if size = offset + n; size > MaxQuickSendFileBytes {
		return 0, fmt.Errorf("attachments are limited to %d MiB each", MaxQuickSendFileBytes>>20)
	}
	return size, nil
}

// StagedFile describes one staged attachment in a quick-send payload; its
// bytes live in the item's staging directory under its index.
type StagedFile struct {
	Name     string `json:"name"`
	MIMEType string `json:"mimeType,omitempty"`
	Size     int    `json:"size"`
}

// staleStagingAge is how old an unadmitted staging directory must be before
// the startup sweep removes it.
const staleStagingAge = time.Hour

func (s *Service) stagingDir(id string) string {
	return filepath.Join(s.opts.QuickSendDir, id)
}

// StageQuickSend stages the uploads of a quick send that is admitted later,
// with QuickSendStaged. The startup sweep keeps them while a held message has
// the id.
func (s *Service) StageQuickSend(id string, files []QuickSendAttachment) ([]StagedFile, error) {
	staged, created, err := s.stageQuickSend(id, files)
	if err == nil && !created {
		err = errors.New("a quick send with this id already has attachments")
	}
	return staged, err
}

// UnstageQuickSend removes the files of a quick send that will not be sent.
func (s *Service) UnstageQuickSend(id string) { s.removeStaging(id) }

// stageQuickSend moves the item's uploads into its staging directory and
// describes them. created is false when the directory already existed: a
// resend of an item whose files are already staged.
func (s *Service) stageQuickSend(id string, files []QuickSendAttachment) (staged []StagedFile, created bool, err error) {
	if s.opts.QuickSendDir == "" {
		return nil, false, errors.New("quick-send attachments are not supported on this host")
	}
	if err := os.MkdirAll(s.opts.QuickSendDir, 0o700); err != nil {
		return nil, false, fmt.Errorf("create quick-send staging: %w", err)
	}
	tmp, err := os.MkdirTemp(s.opts.QuickSendDir, ".tmp-"+id+"-")
	if err != nil {
		return nil, false, fmt.Errorf("create quick-send staging: %w", err)
	}
	for i, f := range files {
		if !quickSendUploadIDPattern.MatchString(f.UploadID) {
			_ = os.RemoveAll(tmp)
			return nil, false, fmt.Errorf("attachment %q has no upload", f.Name)
		}
		dst := filepath.Join(tmp, strconv.Itoa(i))
		if err := os.Rename(s.uploadPath(f.UploadID), dst); err != nil {
			_ = os.RemoveAll(tmp)
			if errors.Is(err, os.ErrNotExist) {
				return nil, false, fmt.Errorf("attachment %q was not uploaded", f.Name)
			}
			return nil, false, fmt.Errorf("stage quick-send attachment: %w", err)
		}
		info, err := os.Stat(dst)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return nil, false, fmt.Errorf("stage quick-send attachment: %w", err)
		}
		staged = append(staged, StagedFile{Name: f.Name, MIMEType: f.MIMEType, Size: int(info.Size())})
	}
	if err := os.Rename(tmp, s.stagingDir(id)); err != nil {
		_ = os.RemoveAll(tmp)
		if _, statErr := os.Stat(s.stagingDir(id)); statErr == nil {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stage quick-send attachments: %w", err)
	}
	return staged, true, nil
}

// removeStaging drops an item's staged files and any cached materialization.
func (s *Service) removeStaging(id string) {
	if s.opts.Files != nil {
		s.opts.Files.Forget(id)
	}
	if s.opts.QuickSendDir == "" {
		return
	}
	if err := os.RemoveAll(s.stagingDir(id)); err != nil {
		slog.Warn("quick-send staging not removed", "event_id", id, "error", err)
	}
}

// quickSendBlocks turns an item's staged attachments into prompt blocks for
// sess.
func (s *Service) quickSendBlocks(id, sessionID string, imageSupport bool, files []StagedFile) ([]agentadapter.PromptBlock, error) {
	if s.opts.Files == nil {
		return nil, errors.New("quick-send attachments are not supported on this host")
	}
	staged := make([]promptfiles.File, len(files))
	for i, f := range files {
		staged[i] = promptfiles.File{Name: f.Name, MIMEType: f.MIMEType, Path: filepath.Join(s.stagingDir(id), strconv.Itoa(i))}
	}
	res, err := s.opts.Files.Prepare(id, sessionID, imageSupport, staged)
	return res.Blocks, err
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
			if held, err := s.opts.Store.HeldMessage(name); err != nil || state == "" && held != nil && held.State != store.HeldDone {
				if err != nil {
					slog.Warn("quick-send held state lookup failed", "event_id", name, "error", err)
				}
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
