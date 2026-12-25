// Package promptfiles turns files a person sent from outside a session into
// prompt blocks for the session that receives them.
package promptfiles

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
)

// File is a file waiting on disk at Path.
type File struct {
	Name, MIMEType, Path string
}

// Options are the places files go.
type Options struct {
	// PutAsset stores an image as a prompt asset of a session.
	PutAsset func(sessionID string, data []byte, mimeType string) (assets.Stored, error)
	// SaveUpload saves a file for a session, returning its path.
	SaveUpload func(sessionID, name string, data []byte) (string, error)
	// HasUploadDirectory reports whether a session's workspace configures a
	// directory that keeps uploads, images included.
	HasUploadDirectory func(sessionID string) (bool, error)
}

// Result is a delivery's files as one session gets them.
type Result struct {
	Blocks []agentadapter.PromptBlock
	// Assets has the image asset ID of each file, "" for the others.
	Assets []string
}

type cached struct {
	sessionID string
	result    Result
}

// Materializer makes prompt blocks. It remembers each delivery's result, so
// retrying it for the same session does not save the files again.
type Materializer struct {
	opts Options
	mu   sync.Mutex
	done map[string]cached
}

func New(opts Options) *Materializer {
	return &Materializer{opts: opts, done: map[string]cached{}}
}

// Forget drops the remembered result of delivery id.
func (m *Materializer) Forget(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.done, id)
}

// Prepare makes delivery id's files available to a session: images become
// prompt assets when the session takes images, up to what one prompt may
// carry. Everything else is saved as an upload (outside its workspace unless
// it configures an upload directory) and named in a note, as the prompt bar
// does.
func (m *Materializer) Prepare(id, sessionID string, imageSupport bool, files []File) (Result, error) {
	m.mu.Lock()
	prior, ok := m.done[id]
	m.mu.Unlock()
	if ok && prior.sessionID == sessionID {
		return prior.result, nil
	}
	if m.opts.SaveUpload == nil {
		return Result{}, errors.New("attachments are not supported on this host")
	}
	keepImages := false
	if imageSupport && m.opts.HasUploadDirectory != nil {
		configured, err := m.opts.HasUploadDirectory(sessionID)
		if err != nil {
			return Result{}, fmt.Errorf("check upload directory: %w", err)
		}
		keepImages = configured
	}
	res := Result{Assets: make([]string, len(files))}
	var paths []string
	images, imageBytes := 0, 0
	for i, f := range files {
		data, err := os.ReadFile(f.Path)
		if err != nil {
			return Result{}, fmt.Errorf("read staged attachment %q: %w", f.Name, err)
		}
		asImage := imageSupport && m.opts.PutAsset != nil && assets.IsPromptImageMIME(f.MIMEType) &&
			images < assets.MaxPromptImages && imageBytes+len(data) <= assets.MaxPromptImageBytes
		if asImage {
			stored, err := m.opts.PutAsset(sessionID, data, f.MIMEType)
			if err != nil {
				slog.Warn("attached image not stored as an asset; saving it as a file", "delivery_id", id, "session_id", sessionID, "name", f.Name, "error", err)
				asImage = false
			} else {
				images++
				imageBytes += len(data)
				res.Assets[i] = stored.AssetID
				res.Blocks = append(res.Blocks, agentadapter.PromptBlock{Type: "image", AssetID: stored.AssetID, MIMEType: stored.MIMEType, Name: f.Name})
			}
		}
		if !asImage || keepImages {
			path, err := m.opts.SaveUpload(sessionID, f.Name, data)
			if err != nil {
				return Result{}, fmt.Errorf("save attachment %q: %w", f.Name, err)
			}
			paths = append(paths, path)
		}
	}
	if len(paths) > 0 {
		res.Blocks = append(res.Blocks, agentadapter.PromptBlock{Type: "text", Text: "\n\n" + SavedNote(paths)})
	}
	slog.Info("attachments prepared for a session", "delivery_id", id, "session_id", sessionID, "files", len(files), "images", images, "uploads", len(paths))
	m.mu.Lock()
	m.done[id] = cached{sessionID: sessionID, result: res}
	m.mu.Unlock()
	return res, nil
}

// SavedNote tells an agent where its files are.
func SavedNote(paths []string) string {
	return "Tandem saved these uploaded files: " + strings.Join(paths, ", ") + ". Read or use them as needed."
}
