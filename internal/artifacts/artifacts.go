// Package artifacts publishes rendered artifacts (docs/artifacts.md) for the
// tandem-artifacts MCP server (internal/artifactsmcp). Every artifact is a
// line of revisions in a git repository (Repo); each publish or update
// commits a revision. A session publish also announces that exact revision
// in the transcript; an automation publish has no transcript.
package artifacts

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/eventlog"
)

// Path is the prefix of the agent-facing HTTP bridge.
const Path = "/internal/artifacts/"

// EventKind is the transcript event announcing a published revision.
const EventKind = "artifact"

// Artifact types. An artifact keeps its type across revisions.
const (
	TypeHTML = "html" // a free-form HTML document
	TypePDF  = "pdf"
)

const pdfMIMEType = "application/pdf"

// IsPDF reports whether an artifact's document is a PDF. Publish holds PDFs to
// this, so it also tells the type of a document fetched without its metadata.
func IsPDF(content []byte) bool { return bytes.HasPrefix(content, []byte("%PDF-")) }

func mimeType(artifactType string) string {
	if artifactType == TypePDF {
		return pdfMIMEType
	}
	return "text/html"
}

// MaxBytes caps one revision's document.
const MaxBytes = assets.MaxAssetBytes

const maxTitleRunes = 200

// Sessions appends to live sessions' transcripts and names sessions.
type Sessions interface {
	AppendEvent(sessionID string, ev eventlog.Event) error
}

// Publisher is the daemon-resolved identity of a session or a script run.
type Publisher struct {
	Owner        string
	FormerOwners []string
	// Transcript is empty when the publisher has no session transcript.
	Transcript string
	// Sandboxed sessions see only their paddler's artifacts and publish
	// confined, private documents (confine.go).
	Sandboxed bool
}

func (p Publisher) owns(rev Revision) bool {
	return rev.PaddlerOwner != "" && (rev.PaddlerOwner == p.Owner || slices.Contains(p.FormerOwners, rev.PaddlerOwner))
}

// sees reports whether p's tools may find and read an artifact whose latest
// revision is rev.
func (p Publisher) sees(rev Revision) bool {
	return p.owns(rev) || !p.Sandboxed && !rev.Private
}

// PaddlerOwner binds a revision to a registration, not a reusable slug.
func PaddlerOwner(slug string, createdAt int64) string {
	return slug + ":" + strconv.FormatInt(createdAt, 10)
}

// Options configures a Service.
type Options struct {
	Token    string
	Repo     *Repo
	Sessions Sessions
	// SessionName names a host-local session for listings ("" if unknown).
	SessionName func(sessionID string) string
	// ResolvePublisher identifies the caller of a bridge operation.
	ResolvePublisher func(callerID string) (Publisher, error)
	// Changed invalidates a pinned dashboard after an owned artifact changes.
	Changed func()
	Now     func() time.Time
}

// Service publishes, lists, and reads artifacts, and serves the MCP bridge
// under Path.
type Service struct{ opts Options }

// New returns a Service.
func New(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.SessionName == nil {
		opts.SessionName = func(string) string { return "" }
	}
	return &Service{opts: opts}
}

// PublishRequest is one artifact_publish call, after the MCP server has read
// any file argument into Content.
type PublishRequest struct {
	SessionID string `json:"sessionId"`
	// ArtifactID, when set, publishes a new revision of that artifact
	// instead of creating one. BaseRevision optionally pins the revision the
	// update was built on, so a concurrent update is refused, not lost.
	ArtifactID   string `json:"artifactId"`
	BaseRevision string `json:"baseRevision"`
	Type         string `json:"type"`
	Title        string `json:"title"`
	Filename     string `json:"filename"`
	Content      string `json:"content"`
	// Data is the document of a TypePDF artifact, base64 in JSON.
	Data []byte `json:"contentBase64"`
	// SourcePath is the file the content was read from, if any. It is shown
	// for provenance only; the daemon never reads it.
	SourcePath string `json:"sourcePath"`
}

func invalid(msg string) error { return errors.New("invalid: " + msg) }

// ErrUnavailable reports a host whose revision repository could not be opened.
var ErrUnavailable = errors.New("artifacts are unavailable on this host (is git installed?)")

// Publish commits a revision and announces it if the publisher has a transcript.
func (s *Service) Publish(ctx context.Context, req PublishRequest) (Revision, error) {
	if s.opts.Repo == nil {
		return Revision{}, ErrUnavailable
	}
	if req.SessionID == "" {
		return Revision{}, invalid("sessionId is required")
	}
	if req.Type == "" {
		req.Type = TypeHTML
	}
	content := []byte(req.Content)
	switch req.Type {
	case TypeHTML:
		if len(bytes.TrimSpace(content)) == 0 {
			return Revision{}, invalid("HTML artifact is empty")
		}
		if !utf8.Valid(content) {
			return Revision{}, invalid("HTML artifact must be UTF-8 text")
		}
	case TypePDF:
		if content = req.Data; !IsPDF(content) {
			return Revision{}, invalid("not a PDF: the file does not start with %PDF-")
		}
	default:
		return Revision{}, invalid("unsupported artifact type " + req.Type + " (supported: html, pdf)")
	}
	if int64(len(content)) > MaxBytes {
		return Revision{}, invalid((&assets.TooLargeError{Limit: MaxBytes}).Error())
	}
	if req.BaseRevision != "" && req.ArtifactID == "" {
		return Revision{}, invalid("baseRevision needs artifactId")
	}
	publisher, err := s.caller(req.SessionID)
	if err != nil {
		return Revision{}, err
	}
	if publisher.Sandboxed {
		if publisher.Owner == "" {
			return Revision{}, invalid("only a paddler's sessions can publish artifacts from a sandbox")
		}
		// confine cannot restrict what a downloaded PDF may load.
		if req.Type != TypeHTML {
			return Revision{}, invalid("only HTML artifacts can be published from a sandbox")
		}
		if content, err = confine(content); err != nil {
			return Revision{}, err
		}
	}
	var previous *Revision
	id := req.ArtifactID
	if id == "" {
		id = NewID()
	} else {
		if !ValidID(id) {
			return Revision{}, invalid("unknown artifactId " + id + "; use artifact_list to find artifacts")
		}
		latest, err := s.Latest(ctx, id)
		if errors.Is(err, ErrNotFound) {
			return Revision{}, invalid("unknown artifactId " + id + "; use artifact_list to find artifacts")
		}
		if err != nil {
			return Revision{}, err
		}
		if !publisher.sees(latest) {
			return Revision{}, invalid("unknown artifactId " + id + "; use artifact_list to find artifacts")
		}
		previous = &latest
	}
	// An update keeps the artifact's ownership, title and download name.
	owner, private := publisher.Owner, publisher.Sandboxed
	title, filename := req.Title, req.Filename
	if previous != nil {
		if previous.PaddlerOwner != "" && !publisher.owns(*previous) {
			return Revision{}, ErrNotOwner
		}
		if previous.Type != req.Type {
			return Revision{}, invalid("artifact " + id + " is " + previous.Type + " and cannot get a " + req.Type + " revision; publish a new artifact")
		}
		owner, private = previous.PaddlerOwner, private || previous.Private
		if strings.TrimSpace(title) == "" {
			title = previous.Title
		}
		if strings.TrimSpace(filename) == "" {
			filename = previous.Filename
		}
	}
	title = cleanTitle(title, req.SourcePath)
	rev, err := s.opts.Repo.Commit(ctx, req.BaseRevision, content, Revision{
		ArtifactID: id, Type: req.Type, Title: title, Filename: downloadName(filename, req.SourcePath, title, req.Type),
		MIMEType: mimeType(req.Type), SessionID: req.SessionID, PaddlerOwner: owner, Private: private, SourcePath: req.SourcePath, CreatedAt: s.opts.Now().UnixMilli(),
	})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return Revision{}, errors.New("conflict: " + strings.TrimPrefix(err.Error(), ErrConflict.Error()+": ") + "; read the latest revision and apply your change to it")
		}
		return Revision{}, err
	}
	rev.Kind = EventKind
	if owner != "" && s.opts.Changed != nil {
		s.opts.Changed()
	}
	if publisher.Transcript != "" && s.opts.Sessions != nil {
		payload, err := json.Marshal(rev)
		if err == nil {
			err = s.opts.Sessions.AppendEvent(publisher.Transcript, eventlog.Event{Kind: EventKind, Payload: payload})
		}
		if err != nil {
			slog.Warn("artifact revision committed but not announced", "session_id", publisher.Transcript, "artifact_id", rev.ArtifactID, "revision", rev.Revision, "error", err)
		}
	}
	return rev, nil
}

// caller identifies the session or script run behind a bridge operation.
func (s *Service) caller(id string) (Publisher, error) {
	if s.opts.ResolvePublisher == nil {
		return Publisher{Transcript: id}, nil
	}
	return s.opts.ResolvePublisher(id)
}

// checkVisible refuses an artifact the caller's tools may not read. The latest
// revision decides for the whole history.
func (s *Service) checkVisible(ctx context.Context, callerID, artifactID string) error {
	caller, err := s.caller(callerID)
	if err != nil {
		return err
	}
	latest, err := s.Latest(ctx, artifactID)
	if err != nil {
		return err
	}
	if !caller.sees(latest) {
		slog.Info("artifact hidden from caller", "session_id", callerID, "artifact_id", artifactID, "sandboxed", caller.Sandboxed, "private", latest.Private)
		return ErrNotFound
	}
	return nil
}

// Latest returns current artifact metadata without reading its document.
func (s *Service) Latest(ctx context.Context, id string) (Revision, error) {
	if s.opts.Repo == nil {
		return Revision{}, ErrUnavailable
	}
	head, err := s.opts.Repo.Head(ctx, id)
	if err != nil {
		return Revision{}, err
	}
	if head == "" {
		return Revision{}, ErrNotFound
	}
	return s.opts.Repo.revisionMeta(ctx, head)
}

// listed names the revision's publishing session, as listed to browsers and
// agents.
func (s *Service) listed(rev Revision) Revision {
	rev.SessionName = s.opts.SessionName(rev.SessionID)
	return rev
}

// Gallery lists the latest revision of every artifact on this host, newest
// first, optionally filtered by a case-insensitive substring of the title,
// id, or session name.
func (s *Service) Gallery(ctx context.Context, query string, limit int) ([]Revision, error) {
	return s.gallery(ctx, query, limit, func(Revision) bool { return true })
}

func (s *Service) gallery(ctx context.Context, query string, limit int, visible func(Revision) bool) ([]Revision, error) {
	if s.opts.Repo == nil {
		return nil, ErrUnavailable
	}
	revs, err := s.opts.Repo.List(ctx)
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	out := make([]Revision, 0, len(revs))
	for _, rev := range revs {
		if !visible(rev) {
			continue
		}
		item := s.listed(rev)
		if query != "" && !strings.Contains(strings.ToLower(item.Title+"\x00"+item.ArtifactID+"\x00"+item.SessionName+"\x00"+item.Filename), query) {
			continue
		}
		out = append(out, item)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

// Revisions lists one artifact's revisions, newest first.
func (s *Service) Revisions(ctx context.Context, artifactID string) ([]Revision, error) {
	if s.opts.Repo == nil {
		return nil, ErrUnavailable
	}
	revs, err := s.opts.Repo.Revisions(ctx, artifactID)
	if err != nil {
		return nil, err
	}
	out := make([]Revision, len(revs))
	for i, rev := range revs {
		out[i] = s.listed(rev)
	}
	return out, nil
}

// Content returns one revision ("" = latest) of an artifact.
func (s *Service) Content(ctx context.Context, artifactID, revision string) ([]byte, Revision, error) {
	if s.opts.Repo == nil {
		return nil, Revision{}, ErrUnavailable
	}
	if !ValidID(artifactID) {
		return nil, Revision{}, ErrNotFound
	}
	return s.opts.Repo.Content(ctx, artifactID, revision)
}

// LegacyEvent is an artifact event logged before revisions existed: its
// artifactId is the SHA-256 of the document, stored as a session asset.
type LegacyEvent struct {
	SessionID string
	Payload   []byte
}

// ImportLegacy gives every pre-revision artifact a one-revision history under
// its original ID (the content hash), so it shows in the gallery and agents
// can update it. The transcript events themselves are left alone. Events are
// expected oldest first; an ID already in the repository is skipped.
func (s *Service) ImportLegacy(ctx context.Context, events []LegacyEvent, read func(sessionID, assetID string) ([]byte, error)) {
	if s.opts.Repo == nil {
		return
	}
	imported := 0
	for _, ev := range events {
		var old Revision
		if err := json.Unmarshal(ev.Payload, &old); err != nil || old.Revision != "" || !ValidID(old.ArtifactID) {
			continue
		}
		if head, err := s.opts.Repo.Head(ctx, old.ArtifactID); err != nil || head != "" {
			continue
		}
		data, err := read(ev.SessionID, old.ArtifactID)
		if err != nil {
			slog.Warn("legacy artifact content unavailable; not imported", "session_id", ev.SessionID, "artifact_id", old.ArtifactID, "error", err)
			continue
		}
		old.SessionID, old.Kind = ev.SessionID, ""
		if old.Type == "" {
			old.Type = TypeHTML
		}
		if old.MIMEType == "" {
			old.MIMEType = mimeType(old.Type)
		}
		if _, err := s.opts.Repo.Commit(ctx, "", data, old); err != nil {
			slog.Warn("legacy artifact import failed", "session_id", ev.SessionID, "artifact_id", old.ArtifactID, "error", err)
			continue
		}
		imported++
	}
	if imported > 0 {
		slog.Info("imported legacy artifacts into the revision repository", "artifacts", imported)
	}
}

// ServeHTTP serves the MCP bridge. A failure is {"error": "..."}; the text
// starts with a machine-readable code when the caller can fix it.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	want, got := "Bearer "+s.opts.Token, r.Header.Get("Authorization")
	if s.opts.Token == "" || len(want) != len(got) || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	op := strings.TrimPrefix(r.URL.Path, Path)
	var req struct {
		PublishRequest
		Revision string `json:"revision"`
		Query    string `json:"query"`
		Limit    int    `json:"limit"`
	}
	// Content is capped by MaxBytes; leave headroom for JSON escaping or base64.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*MaxBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid: request body is not valid JSON or is too large"})
		return
	}
	log := slog.With("op", op, "session_id", req.SessionID, "artifact_id", req.ArtifactID)
	var (
		value any
		err   error
	)
	switch op {
	case "publish":
		log = log.With("type", req.Type, "bytes", len(req.Content)+len(req.Data), "from_file", req.SourcePath != "", "base_revision", req.BaseRevision)
		var rev Revision
		rev, err = s.Publish(r.Context(), req.PublishRequest)
		if err == nil {
			log.Info("artifact revision published", "artifact_id", rev.ArtifactID, "revision", rev.Revision, "revision_number", rev.RevisionNumber, "title", rev.Title)
			rev.Kind = ""
			value = rev
		}
	case "list":
		var (
			caller Publisher
			list   []Revision
		)
		if caller, err = s.caller(req.SessionID); err == nil {
			list, err = s.gallery(r.Context(), req.Query, req.Limit, caller.sees)
		}
		value = map[string]any{"artifacts": list}
	case "revisions":
		var list []Revision
		if err = s.checkVisible(r.Context(), req.SessionID, req.ArtifactID); err == nil {
			list, err = s.Revisions(r.Context(), req.ArtifactID)
		}
		value = map[string]any{"artifactId": req.ArtifactID, "revisions": list}
	case "read":
		var (
			data []byte
			rev  Revision
		)
		if err = s.checkVisible(r.Context(), req.SessionID, req.ArtifactID); err == nil {
			data, rev, err = s.Content(r.Context(), req.ArtifactID, req.Revision)
		}
		if rev.Type == TypePDF {
			value = map[string]any{"revision": s.listed(rev), "contentBase64": data}
		} else {
			value = map[string]any{"revision": s.listed(rev), "content": string(data)}
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown artifacts operation"})
		return
	}
	if err != nil {
		status := http.StatusInternalServerError
		msg := err.Error()
		switch {
		case errors.Is(err, ErrNotFound):
			status, msg = http.StatusNotFound, "not_found: no such artifact or revision; use artifact_list / artifact_revisions"
		case strings.HasPrefix(msg, "invalid: "):
			status = http.StatusBadRequest
		case strings.HasPrefix(msg, "conflict: "):
			status = http.StatusConflict
		}
		log.Warn("artifacts request failed", "error", err)
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	log.Debug("artifacts request served")
	writeJSON(w, http.StatusOK, value)
}

func cleanTitle(title, sourcePath string) string {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" && sourcePath != "" {
		title = path.Base(strings.ReplaceAll(sourcePath, "\\", "/"))
	}
	if title == "" {
		title = "Untitled artifact"
	}
	if utf8.RuneCountInString(title) > maxTitleRunes {
		title = string([]rune(title)[:maxTitleRunes])
	}
	return title
}

// downloadName picks a safe single-component filename with the type's extension.
func downloadName(filename, sourcePath, title, artifactType string) string {
	name := filename
	if name == "" && sourcePath != "" {
		name = path.Base(strings.ReplaceAll(sourcePath, "\\", "/"))
	}
	if name == "" {
		name = title
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r):
			return '-'
		}
		return r
	}, strings.TrimSpace(name))
	name = strings.Trim(name, ". -")
	if utf8.RuneCountInString(name) > 120 {
		name = string([]rune(name)[:120])
	}
	if name == "" {
		name = "artifact"
	}
	ext := strings.ToLower(path.Ext(name))
	if ext == "."+artifactType || artifactType == TypeHTML && ext == ".htm" {
		return name
	}
	return name + "." + artifactType
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
