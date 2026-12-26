// Package dashboardhost serves paddlers' pinned dashboards to people using
// Telegram (docs/channels.md, "Dashboards"). It has its own listener and
// carries nothing else of Tandem: no UI, no API, no daemon token. A person
// signs in with the identity Telegram signs for the paddler's bot, and every
// request rechecks their link and their level on that dashboard.
package dashboardhost

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// loginAge is how long after Telegram signed an identity it can log in.
	// Reloading the page and a daemon restart reuse the same identity.
	loginAge = time.Hour
	// sessionAge ends a session; the page then has to be opened again.
	sessionAge = 12 * time.Hour
	// changesWait is how long a changes request waits for one.
	changesWait = 25 * time.Second
	// requestTimeout bounds a read or write, as for the Tandem UI.
	requestTimeout = 10 * time.Second
	// maxBody fits a 64 KB document and its request.
	maxBody = 256 << 10
)

// Dashboards reads and writes through pinned dashboards. The As functions
// apply a person's level and the dashboard's allowed collections; the others
// are the owner's.
type Dashboards interface {
	ReadDashboard(context.Context, orchestration.DashboardRead) (any, error)
	WriteDashboard(context.Context, orchestration.DashboardWrite) (any, error)
	ReadDashboardAs(ctx context.Context, person string, req orchestration.DashboardRead) (any, error)
	WriteDashboardAs(ctx context.Context, person string, req orchestration.DashboardWrite) (any, error)
}

type Options struct {
	Store      *store.Store
	Dashboards Dashboards
	// Content returns an artifact revision's document.
	Content func(ctx context.Context, artifactID, revision string) ([]byte, artifacts.Revision, error)
	// Files is the built page (ui/dist/dashboard-host).
	Files fs.FS
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Server is the listener's handler.
type Server struct {
	opts Options
	mux  *http.ServeMux

	mu       sync.Mutex
	sessions map[[sha256.Size]byte]session
	// version counts dashboard changes; changed is closed at the next one.
	version int64
	changed chan struct{}
}

// session is one opened page, held in memory only.
type session struct {
	slug    string
	userID  int64
	handle  string
	expires time.Time
}

func New(opts Options) *Server {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, mux: http.NewServeMux(), sessions: map[[sha256.Size]byte]session{}, changed: make(chan struct{})}
	s.mux.HandleFunc("GET /d/{slug}", s.page)
	s.mux.Handle("GET /assets/", http.FileServerFS(opts.Files))
	s.mux.HandleFunc("POST /api/login", s.login)
	s.mux.HandleFunc("POST /api/view", s.authenticated(s.view))
	s.mux.HandleFunc("POST /api/read", s.authenticated(s.read))
	s.mux.HandleFunc("POST /api/write", s.authenticated(s.write))
	s.mux.HandleFunc("POST /api/changes", s.authenticated(s.changes))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.mux.ServeHTTP(w, r)
}

// Changed tells open pages that a pin, an access setting or a collection may
// have changed.
func (s *Server) Changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.version++
	close(s.changed)
	s.changed = make(chan struct{})
}

// page serves the same page for every slug, so it does not tell which exist.
func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	// Only Telegram Web frames the page. No other policy: the dashboard's
	// srcdoc frame would inherit it, and dashboards may load from anywhere.
	w.Header().Set("Content-Security-Policy", "frame-ancestors https://web.telegram.org")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFileFS(w, r, s.opts.Files, "index.html")
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct{ Slug, InitData string }
	if !decode(w, r, &req) {
		return
	}
	refuse := func(reason, message string, args ...any) {
		slog.Warn("dashboard login refused", append([]any{"paddler", req.Slug, "reason", reason, "remote", r.RemoteAddr}, args...)...)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": message})
	}
	fail := func(err error) {
		slog.Error("dashboard login failed", "paddler", req.Slug, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Tandem could not check your access."})
	}
	const unverified = "Telegram could not confirm who you are. Close this page and open the dashboard from Telegram again."
	// A dashboard link made before the paddler was renamed still works.
	row, err := s.opts.Store.PaddlerByRef(req.Slug)
	if err != nil {
		fail(err)
		return
	}
	if row == nil {
		refuse("no such paddler", unverified)
		return
	}
	bot, err := s.opts.Store.TelegramBot(row.Slug)
	if err != nil {
		fail(err)
		return
	}
	if bot == nil {
		refuse("no bot", unverified)
		return
	}
	userID, err := verifyInitData(req.InitData, bot.Token, s.opts.Now())
	if err != nil {
		refuse(err.Error(), unverified)
		return
	}
	link, err := s.opts.Store.TelegramLinkByUser(row.Slug, userID)
	if err != nil {
		fail(err)
		return
	}
	if link == nil {
		refuse("not linked", "Your Telegram account is not linked to this paddler. Ask its owner for an invite.", "telegram_user", userID)
		return
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		fail(err)
		return
	}
	token := base64.RawURLEncoding.EncodeToString(secret[:])
	now := s.opts.Now()
	s.mu.Lock()
	for key, old := range s.sessions {
		if !now.Before(old.expires) {
			delete(s.sessions, key)
		}
	}
	s.sessions[sha256.Sum256([]byte(token))] = session{slug: row.Slug, userID: userID, handle: link.Handle, expires: now.Add(sessionAge)}
	version := s.version
	s.mu.Unlock()
	slog.Info("dashboard login", "paddler", row.Slug, "person", link.Handle, "remote", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"session": token, "version": version})
}

// verifyInitData checks a Mini App's initData against the bot's token and
// returns the Telegram user it was signed for
// (https://core.telegram.org/bots/webapps#validating-data-received-via-the-mini-app).
func verifyInitData(initData, botToken string, now time.Time) (int64, error) {
	values, err := url.ParseQuery(initData)
	if err != nil {
		return 0, errors.New("malformed identity")
	}
	hash, err := hex.DecodeString(values.Get("hash"))
	if err != nil {
		return 0, errors.New("malformed signature")
	}
	lines := make([]string, 0, len(values))
	for key, v := range values {
		if key != "hash" {
			lines = append(lines, key+"="+v[0])
		}
	}
	slices.Sort(lines)
	key := hmac.New(sha256.New, []byte("WebAppData"))
	key.Write([]byte(botToken))
	mac := hmac.New(sha256.New, key.Sum(nil))
	mac.Write([]byte(strings.Join(lines, "\n")))
	if !hmac.Equal(mac.Sum(nil), hash) {
		return 0, errors.New("wrong signature")
	}
	signed, err := strconv.ParseInt(values.Get("auth_date"), 10, 64)
	if err != nil {
		return 0, errors.New("no signing time")
	}
	if now.Sub(time.Unix(signed, 0)) > loginAge {
		return 0, errors.New("identity too old")
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(values.Get("user")), &user); err != nil || user.ID == 0 {
		return 0, errors.New("no user")
	}
	return user.ID, nil
}

func (s *Server) authenticated(next func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		key := sha256.Sum256([]byte(token))
		s.mu.Lock()
		sess, ok := s.sessions[key]
		s.mu.Unlock()
		if ok {
			// Unlinking someone ends their sessions.
			link, err := s.opts.Store.TelegramLinkByUser(sess.slug, sess.userID)
			if err != nil {
				slog.Error("dashboard session check failed", "paddler", sess.slug, "person", sess.handle, "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Tandem could not check your access."})
				return
			}
			ok = link != nil && link.Handle == sess.handle && s.opts.Now().Before(sess.expires)
			if !ok {
				slog.Info("dashboard session ended", "paddler", sess.slug, "person", sess.handle, "linked", link != nil)
				s.mu.Lock()
				delete(s.sessions, key)
				s.mu.Unlock()
			}
		}
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "This dashboard session has ended."})
			return
		}
		next(w, r, sess)
	}
}

func (s *Server) readAs(ctx context.Context, sess session, req orchestration.DashboardRead) (any, error) {
	req.Slug = sess.slug
	if sess.handle == messaging.OwnerHandle {
		return s.opts.Dashboards.ReadDashboard(ctx, req)
	}
	return s.opts.Dashboards.ReadDashboardAs(ctx, sess.handle, req)
}

// view returns the pinned revision, with its document unless the page
// already has it.
func (s *Server) view(w http.ResponseWriter, r *http.Request, sess session) {
	var req struct{ Have string }
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	out, err := s.readAs(ctx, sess, orchestration.DashboardRead{Op: "view"})
	if err != nil {
		refused(w, sess, "view", err)
		return
	}
	rev := out.(artifacts.Revision)
	view := map[string]string{"artifactId": rev.ArtifactID, "revision": rev.Revision, "title": rev.Title}
	if req.Have != rev.ArtifactID+"/"+rev.Revision {
		html, _, err := s.opts.Content(ctx, rev.ArtifactID, rev.Revision)
		if err != nil {
			refused(w, sess, "view", err)
			return
		}
		view["html"] = string(html)
		slog.Info("dashboard opened", "paddler", sess.slug, "person", sess.handle, "artifact_id", rev.ArtifactID, "revision", rev.Revision)
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) read(w http.ResponseWriter, r *http.Request, sess session) {
	var req struct {
		Op, ArtifactID, Revision string
		Paddler, Collection, ID  string
		OrderBy, Cursor          string
		Where                    json.RawMessage
		Limit                    int
	}
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	out, err := s.readAs(ctx, sess, orchestration.DashboardRead{
		Op: req.Op, ArtifactID: req.ArtifactID, Revision: req.Revision,
		Paddler: req.Paddler, Collection: req.Collection, ID: req.ID,
		OrderBy: req.OrderBy, Cursor: req.Cursor, Where: req.Where, Limit: req.Limit,
	})
	if err != nil {
		refused(w, sess, req.Op, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": out})
}

func (s *Server) write(w http.ResponseWriter, r *http.Request, sess session) {
	var req struct {
		Op, ArtifactID, Revision string
		Collection, ID           string
		Data, Merge              json.RawMessage
		IfRevision               *int64
	}
	if !decode(w, r, &req) {
		return
	}
	// A write that arrived is finished even if the page closes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
	defer cancel()
	write := orchestration.DashboardWrite{
		Op: req.Op, Slug: sess.slug, ArtifactID: req.ArtifactID, Revision: req.Revision,
		Collection: req.Collection, ID: req.ID, Data: req.Data, Merge: req.Merge, IfRevision: req.IfRevision,
	}
	var out any
	var err error
	if sess.handle == messaging.OwnerHandle {
		out, err = s.opts.Dashboards.WriteDashboard(ctx, write)
	} else {
		out, err = s.opts.Dashboards.WriteDashboardAs(ctx, sess.handle, write)
	}
	if err != nil {
		refused(w, sess, req.Op, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": out})
}

// changes waits until the version differs from the page's, or a while.
func (s *Server) changes(w http.ResponseWriter, r *http.Request, _ session) {
	var req struct{ Version int64 }
	if !decode(w, r, &req) {
		return
	}
	s.mu.Lock()
	version, changed := s.version, s.changed
	s.mu.Unlock()
	if version == req.Version {
		timer := time.NewTimer(changesWait)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		case <-changed:
			s.mu.Lock()
			version = s.version
			s.mu.Unlock()
		}
	}
	writeJSON(w, http.StatusOK, map[string]int64{"version": version})
}

func refused(w http.ResponseWriter, sess session, op string, err error) {
	slog.Info("dashboard request refused", "paddler", sess.slug, "person", sess.handle, "op", op, "error", err)
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(out); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "malformed request"})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
