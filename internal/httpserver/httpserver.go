// Package httpserver implements Tandem's authenticated asset API and static
// React application serving. WebSocket upgrades are intentionally layered on
// top by the daemon in a later migration phase.
package httpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/ui"
	"github.com/aiguy110/tandem/internal/voice"
)

// MaxUploadBytes is deliberately generous for video and other workspace files.
const MaxUploadBytes = 1000 * 1024 * 1024

const noCache = "no-cache, no-store, must-revalidate"

type AssetStore interface {
	Put(sessionID string, data []byte, declaredMIME string) (assets.Stored, error)
	Get(sessionID, assetID string) (assets.Stored, error)
}

type UploadStore interface {
	Save(sessionID, name string, data []byte) (string, error)
}

type configuredUploadStore interface {
	HasConfiguredDirectory(sessionID string) (bool, error)
}

type Options struct {
	Token string
	// Version identifies the daemon serving this UI. It is intentionally
	// available without bearer authentication: the UI needs it before a user
	// has supplied a token, and it contains no sensitive information.
	Version            string
	BootstrapURL       string
	UIDir              string
	UI                 fs.FS
	Assets             AssetStore
	Uploads            UploadStore
	AgentExists        func(string) bool
	Voice              voice.Renderer
	MessageText        func(sessionID string, seq int64) (string, error)
	RenderMessageAudio func(context.Context, string, int64) (voice.Audio, error)
	// ArtifactContent returns one artifact revision's document. The session
	// in the URL only routes the request to the host that owns the artifact.
	ArtifactContent func(ctx context.Context, sessionID, artifactID, revision string) ([]byte, error)
	// QuickSendUpload stores a file for a later quick_send to a paddler on
	// hostID (empty: this host) and returns the id the send names it by.
	QuickSendUpload func(ctx context.Context, hostID string, body io.Reader) (uploadID string, size int64, err error)
}

var ErrMessageNotFound = errors.New("transcript message not found")

type Handler struct{ opts Options }

func New(opts Options) http.Handler {
	if opts.UI == nil && opts.UIDir == "" {
		if embedded, ok := ui.Filesystem(); ok {
			opts.UI = embedded
		}
	}
	return &Handler{opts: opts}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// URL.Path is already percent-decoded. Refuse dot segments before route
	// dispatch so encoded traversal cannot turn into a SPA response.
	if unsafePath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	if r.URL.Path == "/version" {
		h.serveVersion(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.serveAPI(w, r)
		return
	}
	h.serveUI(w, r)
}

func (h *Handler) serveVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", noCache)
	writeJSON(w, http.StatusOK, map[string]string{"version": h.opts.Version})
}

func unsafePath(p string) bool {
	for _, segment := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if segment == "." || segment == ".." || strings.ContainsRune(segment, 0) {
			return true
		}
	}
	return false
}

func (h *Handler) serveAPI(w http.ResponseWriter, r *http.Request) {
	if !bearerMatches(r.Header.Get("Authorization"), h.opts.Token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if r.URL.Path == "/api/quick-send/uploads" && r.Method == http.MethodPost && h.opts.QuickSendUpload != nil {
		h.quickSendUpload(w, r)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 || len(parts) > 6 || parts[0] != "api" || parts[1] != "agents" {
		http.NotFound(w, r)
		return
	}
	sessionID, err := url.PathUnescape(parts[2])
	if err != nil || sessionID == "" {
		http.NotFound(w, r)
		return
	}
	// Artifact revisions are host-owned; the publisher may be a script run
	// or a deleted session. The session segment only routes to the host.
	if h.opts.ArtifactContent != nil && parts[3] == "artifacts" && r.Method == http.MethodGet && len(parts) == 6 {
		h.artifactRevision(w, r, sessionID, parts[4], parts[5])
		return
	}
	if h.opts.AgentExists == nil || !h.opts.AgentExists(sessionID) {
		http.NotFound(w, r)
		return
	}
	if (h.opts.Assets != nil || h.opts.Uploads != nil) && parts[3] == "assets" && r.Method == http.MethodPost && len(parts) == 4 {
		h.upload(w, r, sessionID)
		return
	}
	if h.opts.Assets != nil && parts[3] == "assets" && r.Method == http.MethodGet && len(parts) == 5 {
		h.download(w, r, sessionID, parts[4])
		return
	}
	if parts[3] == "messages" && len(parts) == 6 && parts[5] == "audio" && r.Method == http.MethodPost {
		seq, parseErr := strconv.ParseInt(parts[4], 10, 64)
		if parseErr != nil || seq < 1 {
			http.NotFound(w, r)
			return
		}
		h.renderAudio(w, r, sessionID, seq)
		return
	}
	http.NotFound(w, r)
}

func (h *Handler) renderAudio(w http.ResponseWriter, r *http.Request, sessionID string, seq int64) {
	if h.opts.RenderMessageAudio != nil {
		audio, err := h.opts.RenderMessageAudio(r.Context(), sessionID, seq)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		h.writeAudio(w, audio)
		return
	}
	if h.opts.Voice == nil || h.opts.MessageText == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "voice rendering is not configured; run tandem setup"})
		return
	}
	text, err := h.opts.MessageText(sessionID, seq)
	if err != nil {
		if errors.Is(err, ErrMessageNotFound) {
			http.NotFound(w, r)
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load transcript message: " + err.Error()})
		}
		return
	}
	audio, err := h.opts.Voice.Render(r.Context(), text)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	h.writeAudio(w, audio)
}

func (h *Handler) writeAudio(w http.ResponseWriter, audio voice.Audio) {
	w.Header().Set("Content-Type", audio.MIMEType)
	w.Header().Set("Content-Length", strconv.Itoa(len(audio.Data)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(audio.Data)
}

func bearerMatches(header, token string) bool {
	want := "Bearer " + token
	return token != "" && len(header) == len(want) && subtle.ConstantTimeCompare([]byte(header), []byte(want)) == 1
}

func (h *Handler) upload(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.ContentLength > MaxUploadBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("file exceeds %d byte limit", MaxUploadBytes)})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	name := uploadName(r.Header.Get("X-File-Name"))
	result := map[string]any{}
	isImage := assets.IsPromptImageMIME(r.Header.Get("Content-Type"))
	storeImage := h.opts.Assets != nil && isImage && (h.opts.Uploads == nil || r.Header.Get("X-Store-Image-Asset") == "true")
	saveUpload := h.opts.Uploads != nil
	if storeImage {
		if configured, ok := h.opts.Uploads.(configuredUploadStore); ok {
			keepInWorkspace, err := configured.HasConfiguredDirectory(sessionID)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			saveUpload = keepInWorkspace
		}
	}
	if saveUpload {
		path, err := h.opts.Uploads.Save(sessionID, name, data)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		result["upload"] = map[string]any{"path": path, "name": name, "size": len(data)}
	}
	if storeImage {
		stored, err := h.opts.Assets.Put(sessionID, data, r.Header.Get("Content-Type"))
		if err != nil {
			status := http.StatusInternalServerError
			var tooLarge *assets.TooLargeError
			var unsupported *assets.UnsupportedError
			switch {
			case errors.As(err, &tooLarge):
				status = http.StatusRequestEntityTooLarge
			case errors.As(err, &unsupported):
				status = http.StatusUnsupportedMediaType
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		result["asset"] = map[string]any{"assetId": stored.AssetID, "mimeType": stored.MIMEType, "size": stored.Size, "name": name}
	}
	writeJSON(w, http.StatusCreated, result)
}

// quickSendUpload streams a quick-send attachment to its paddler's host
// without holding it in memory here.
func (h *Handler) quickSendUpload(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("hostId")
	started := time.Now()
	id, size, err := h.opts.QuickSendUpload(r.Context(), hostID, r.Body)
	if err != nil {
		slog.Warn("quick-send upload failed", "host_id", hostID, "content_length", r.ContentLength, "error", err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	slog.Info("quick-send upload stored", "host_id", hostID, "upload_id", id, "bytes", size, "duration", time.Since(started))
	writeJSON(w, http.StatusCreated, map[string]any{"uploadId": id, "size": size})
}

func uploadName(raw string) string {
	if decoded, err := url.PathUnescape(raw); err == nil && raw != "" {
		raw = decoded
	}
	if raw == "" {
		raw = "image"
	}
	raw = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, raw)
	if utf8.RuneCountInString(raw) > 255 {
		runes := []rune(raw)
		raw = string(runes[:255])
	}
	return raw
}

// artifactRevision serves GET /api/agents/<session>/artifacts/<id>/<revision>.
// A revision is immutable, so it caches like an asset, and like a non-image
// asset it can never run on the daemon's origin.
func (h *Handler) artifactRevision(w http.ResponseWriter, r *http.Request, sessionID, artifactID, revision string) {
	data, err := h.opts.ArtifactContent(r.Context(), sessionID, artifactID, revision)
	if err != nil {
		slog.Info("artifact revision fetch failed", "session_id", sessionID, "artifact_id", artifactID, "revision", revision, "error", err)
		http.NotFound(w, r)
		return
	}
	contentType := "text/html; charset=utf-8"
	if artifacts.IsPDF(data) {
		contentType = "application/pdf"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", "attachment")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handler) download(w http.ResponseWriter, r *http.Request, sessionID, assetID string) {
	stored, err := h.opts.Assets.Get(sessionID, assetID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", stored.MIMEType)
	w.Header().Set("Content-Length", fmt.Sprint(stored.Size))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !assets.IsPromptImageMIME(stored.MIMEType) {
		// HTML artifacts are agent-authored: the UI renders them in a
		// sandboxed iframe, and they must never run on the daemon's origin.
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(stored.Data)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (h *Handler) serveUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if rel == "." || rel == "" {
		rel = "index.html"
	}
	data, found := h.readUI(rel)
	if !found && path.Ext(rel) == "" {
		data, found = h.readUI("index.html")
		if found {
			rel = "index.html"
		}
	}
	if !found {
		if rel != "index.html" && path.Ext(rel) != "" {
			http.NotFound(w, r)
			return
		}
		data = []byte(placeholder(h.opts.BootstrapURL, h.opts.UIDir != ""))
		rel = "index.html"
	}
	w.Header().Set("Content-Type", contentType(rel))
	w.Header().Set("Cache-Control", noCache)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (h *Handler) readUI(name string) ([]byte, bool) {
	if !fs.ValidPath(name) {
		return nil, false
	}
	if h.opts.UIDir != "" {
		root, err := os.OpenRoot(h.opts.UIDir)
		if err != nil {
			return nil, false
		}
		defer root.Close()
		file, err := root.Open(name)
		if err != nil {
			return nil, false
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		return data, err == nil
	}
	if h.opts.UI == nil {
		return nil, false
	}
	data, err := fs.ReadFile(h.opts.UI, name)
	return data, err == nil
}

func contentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript"
	case ".css":
		return "text/css"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".wasm":
		return "application/wasm"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".ttf":
		return "font/ttf"
	}
	if detected := mime.TypeByExtension(path.Ext(name)); detected != "" {
		return detected
	}
	return "application/octet-stream"
}

func placeholder(bootstrapURL string, configured bool) string {
	state := "No UI is built into this development executable (set <code>TANDEM_UI_DIR</code> to serve one)."
	if configured {
		state = "No <code>index.html</code> was found in the configured UI dir."
	}
	// Never include a query token. Bootstrap tokens belong in URL fragments,
	// which browsers do not send in requests or Referer headers.
	if parsed, err := url.Parse(bootstrapURL); err == nil {
		parsed.RawQuery = ""
		bootstrapURL = parsed.String()
	}
	return `<!doctype html><meta charset="utf-8"><title>Tandem daemon</title>
<style>body{font:14px/1.6 system-ui,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem;color:#222}code{background:#f2f2f2;padding:.1em .3em;border-radius:3px}</style>
<h1>Tandem daemon</h1><p>` + state + `</p>
<p>Connect a client to the WebSocket on this same port, presenting the bearer token:</p>
<p><code>ws://&lt;host&gt;/?token=&lt;token&gt;</code></p>
<p>Bootstrap URL (token in the URL fragment, never sent to the server):<br><code>` + htmlEscape(bootstrapURL) + `</code></p>`
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")
	return r.Replace(s)
}
