package paddler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	// threadSessionCap is how many sessions of a per-thread paddler work at
	// once: its inbox works that many threads concurrently.
	threadSessionCap = 3
	// threadIdleClose is how long a thread session may sit idle before the
	// sweep saves its memory and closes it. Its thread mapping is kept, so a
	// later message on the thread reloads it.
	threadIdleClose  = 24 * time.Hour
	threadSweepEvery = 10 * time.Minute
	// seedTailChars bounds the transcript tail a replacement session is
	// seeded with (about 16k tokens).
	seedTailChars = 64 << 10
)

// lanesFor is how many inbox lanes a session policy works at once.
func lanesFor(policy string) int {
	if policy == perThread {
		return threadSessionCap
	}
	return 1
}

// syncLanes records the manifest's lane count, which the inbox claim reads.
func (s *Service) syncLanes(slug string, m Manifest) {
	if err := s.opts.Store.SetPaddlerLanes(slug, lanesFor(m.Session)); err != nil {
		slog.Error("paddler inbox lanes not recorded", "paddler", slug, "session_policy", m.Session, "error", err)
	}
}

// SyncLanes records every registered paddler's inbox lane count from its
// paddler.md. The daemon runs it at startup, before the inbox dispatches.
func (s *Service) SyncLanes(ctx context.Context) {
	rows, err := s.opts.Store.Paddlers()
	if err != nil {
		slog.Error("paddler lane sync failed", "error", err)
		return
	}
	for _, row := range rows {
		if row.Status == archived {
			continue
		}
		h, err := s.existingHome(ctx, row.Home)
		if err != nil {
			slog.Warn("paddler lane sync skipped: home unavailable", "paddler", row.Slug, "error", err)
			continue
		}
		m, err := s.manifest(h)
		if err != nil {
			slog.Warn("paddler lane sync skipped: paddler.md invalid", "paddler", row.Slug, "error", err)
			continue
		}
		s.syncLanes(row.Slug, m)
	}
}

// SessionFor returns the session that works an inbox item of lane: for a
// per-thread paddler, the session holding that conversation thread (reloaded
// or replaced when closed, started when new); otherwise, and for items of no
// lane, the paddler's primary under its session policy.
// Errors: messaging.ErrPaddlerPaused, messaging.ErrPaddlerUnknown.
func (s *Service) SessionFor(ctx context.Context, slug, lane string) (*session.Session, error) {
	if err := validateSlug(slug); err != nil {
		return nil, messaging.ErrPaddlerUnknown
	}
	if lane == "" {
		return s.startPrimary(ctx, slug, nil, false)
	}
	row, err := s.lookup(slug)
	if err != nil {
		return nil, err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return nil, err
	}
	m, err := s.manifest(h)
	if err != nil {
		return nil, err
	}
	if m.Session != perThread {
		// A thread started by a session spawned for a prompt mention stays
		// with that session while it is open; other work goes to the primary.
		if t, err := s.opts.Store.PaddlerThread(slug, lane); err == nil && t != nil {
			if live := s.opts.Sessions.Get(t.Session); live != nil {
				return live, nil
			}
		}
		return s.startPrimary(ctx, slug, nil, false)
	}
	if row.Status == paused {
		return nil, messaging.ErrPaddlerPaused
	}
	return s.threadSession(ctx, slug, lane, h, "", nil)
}

// SessionWith returns the session holding lane, starting it with the user's
// own settings instead of the charter's. Whatever the session policy, it is a
// session of its own: a running one keeps the settings it started with.
// Errors: messaging.ErrPaddlerPaused, messaging.ErrPaddlerUnknown.
func (s *Service) SessionWith(ctx context.Context, slug, lane string, o orchestration.SessionOverrides) (*session.Session, error) {
	if lane == "" {
		return nil, errors.New("a session with its own settings needs a thread")
	}
	return s.spawnThread(ctx, slug, lane, "", &o)
}

// SpawnMentioned starts a fresh session of paddler slug for a prompt's
// `@new-paddler-session:` reference, whatever its session policy. The
// session holds a thread of its own, so it speaks for the paddler and
// replies to it come back to it; name, when set, is its display name.
func (s *Service) SpawnMentioned(ctx context.Context, slug, name string) (*session.Session, error) {
	return s.spawnThread(ctx, slug, "mention:"+rand.Text(), name, nil)
}

// spawnThread finds or starts the session holding lane under any policy.
func (s *Service) spawnThread(ctx context.Context, slug, lane, name string, o *orchestration.SessionOverrides) (*session.Session, error) {
	if err := validateSlug(slug); err != nil {
		return nil, messaging.ErrPaddlerUnknown
	}
	row, err := s.lookup(slug)
	if err != nil {
		return nil, err
	}
	if row.Status == paused {
		return nil, messaging.ErrPaddlerPaused
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return nil, err
	}
	return s.threadSession(ctx, slug, lane, h, name, o)
}

// PaddlerOfSession reports the slug when id is a live session speaking for
// an active or paused paddler: its primary or one of its thread sessions.
func (s *Service) PaddlerOfSession(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	slug, err := s.opts.Store.PaddlerSlugForSession(id)
	if err != nil {
		slog.Error("look up paddler session failed", "session_id", id, "error", err)
		return "", false
	}
	return slug, slug != "" && s.opts.Sessions.Get(id) != nil
}

// LiveSession returns the live session a notice on thread should reach
// without starting one: the session holding thread, else the primary, else
// the most recently active thread session (a per-thread paddler usually has
// no primary).
func (s *Service) LiveSession(slug, thread string) *session.Session {
	if thread != "" {
		t, err := s.opts.Store.PaddlerThread(slug, thread)
		if err != nil {
			slog.Error("look up paddler thread failed", "paddler", slug, "thread", thread, "error", err)
		} else if t != nil {
			if live := s.opts.Sessions.Get(t.Session); live != nil {
				return live
			}
		}
	}
	row, err := s.opts.Store.Paddler(slug)
	if err != nil || row == nil {
		return nil
	}
	if primary := s.livePrimary(row); primary != nil {
		return primary
	}
	held, err := s.opts.Store.PaddlerThreadSessions(slug)
	if err != nil {
		slog.Error("look up paddler thread sessions failed", "paddler", slug, "error", err)
		return nil
	}
	for _, t := range held {
		if live := s.opts.Sessions.Get(t.Session); live != nil {
			return live
		}
	}
	return nil
}

// NoteThread records that sessionID, a session of a per-thread paddler,
// took part in thread, so replies on it come back to this session. A thread
// already held by another session keeps its holder.
func (s *Service) NoteThread(sessionID, thread string) {
	if thread == "" {
		return
	}
	slug, ok := s.PaddlerOfSession(sessionID)
	if !ok {
		return
	}
	added, err := s.opts.Store.AddPaddlerThread(slug, thread, sessionID)
	if err != nil {
		slog.Error("paddler thread not recorded", "paddler", slug, "session_id", sessionID, "thread", thread, "error", err)
		return
	}
	if added {
		slog.Info("paddler thread recorded for outbound message", "paddler", slug, "session_id", sessionID, "thread", thread)
	}
}

// threadSession finds or starts the session holding one thread. o, when set,
// replaces the charter's settings for a session it starts.
func (s *Service) threadSession(ctx context.Context, slug, lane string, h home, name string, o *orchestration.SessionOverrides) (*session.Session, error) {
	defer s.gate(slug)()
	row, err := s.lookup(slug)
	if err != nil {
		return nil, err
	}
	if row.Status == paused {
		return nil, messaging.ErrPaddlerPaused
	}
	log := slog.With("paddler", slug, "thread", lane)
	t, err := s.opts.Store.PaddlerThread(slug, lane)
	if err != nil {
		return nil, err
	}
	seed := ""
	if t != nil {
		declared, err := s.manifest(h)
		if err != nil {
			return nil, err
		}
		if live := s.opts.Sessions.Get(t.Session); live != nil && sandboxMatches(declared, live) {
			if err := s.opts.Store.SetPaddlerThread(slug, lane, live.ID); err != nil {
				log.Warn("paddler thread activity not recorded", "session_id", live.ID, "error", err)
			}
			return live, nil
		}
		revived, err := s.revive(ctx, slug, t.Session, declared.Sandbox)
		if err == nil {
			if err := s.opts.Store.SetPaddlerThread(slug, lane, revived.ID); err != nil {
				log.Warn("paddler thread activity not recorded", "session_id", revived.ID, "error", err)
			}
			s.changed()
			return revived, nil
		}
		log.Warn("paddler thread session could not be reloaded; starting a seeded replacement", "session_id", t.Session, "error", err)
		if seed, err = seedNote(s.opts.Store, t.Session); err != nil {
			log.Warn("paddler thread seed unavailable; replacement starts from the charter only", "session_id", t.Session, "error", err)
		}
	}
	m, snapshot, err := s.snapshot(h)
	if err != nil {
		return nil, err
	}
	if seed != "" {
		snapshot += "\n\n" + seed
	}
	m = m.override(o)
	started := time.Now()
	fresh, err := s.opts.Sessions.SpawnPaddler(ctx, registry.PaddlerSpawn{Repo: s.workspaceFor(m, h), Profile: m.Profile, PermissionMode: m.PermissionMode, Browser: m.Browser, Sandbox: m.Sandbox, Name: name, OneOff: o != nil, Paddler: agentadapter.PaddlerSpec{Slug: slug, Primary: true, Context: snapshot}})
	if err != nil {
		return nil, err
	}
	if err := s.opts.Store.SetPaddlerThread(slug, lane, fresh.ID); err != nil {
		if closeErr := s.close(context.WithoutCancel(ctx), fresh.ID); closeErr != nil {
			err = errors.Join(err, registry.ErrSpawnRollback, closeErr)
		}
		return nil, err
	}
	action := "thread_session"
	switch {
	case t != nil:
		action = "thread_session_replaced"
	case strings.HasPrefix(lane, "mention:"):
		action = "mention_session"
	}
	_ = s.audit(slug, "user", action, fresh.ID)
	s.changed()
	if s.opts.Sessions.Get(fresh.ID) == nil {
		return nil, errors.New("new paddler thread session closed during launch")
	}
	log.Info("paddler thread session ready", "session_id", fresh.ID, "action", action, "seeded", seed != "", "own_settings", o != nil, "duration", time.Since(started))
	return fresh, nil
}

// revive reloads a closed thread session into its harness (session/load).
// A harness that cannot load it would start over without the conversation,
// so that session is closed again and an error returned: the caller then
// starts a seeded replacement.
func (s *Service) revive(ctx context.Context, slug, sessionID, sandbox string) (*session.Session, error) {
	defer s.gate("revive\x00" + sessionID)()
	rec, err := s.opts.Store.Session(sessionID)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		var spec agentadapter.Spec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return nil, err
		}
		if spec.Workspace.Sandbox != sandbox {
			return nil, fmt.Errorf("the session ran in sandbox %q but the paddler now uses %q", spec.Workspace.Sandbox, sandbox)
		}
	}
	if live := s.opts.Sessions.Get(sessionID); live != nil {
		return live, nil
	}
	if rec == nil || rec.ExternalSessionID == nil || *rec.ExternalSessionID == "" {
		return nil, errors.New("the session has no harness conversation to reload")
	}
	started := time.Now()
	revived, err := s.opts.Sessions.Resume(ctx, sessionID, "", "", "tandem")
	if err != nil {
		return nil, err
	}
	if revived.ExternalSessionID() != *rec.ExternalSessionID {
		if err := s.close(context.WithoutCancel(ctx), revived.ID); err != nil {
			slog.Warn("unloaded paddler thread session could not be closed again", "paddler", slug, "session_id", revived.ID, "error", err)
		}
		return nil, errors.New("the harness started a new conversation instead of loading the old one")
	}
	slog.Info("paddler thread session reloaded", "paddler", slug, "session_id", revived.ID, "duration", time.Since(started))
	return revived, nil
}

// Workspace is the repository a new session of slug starts in. Quick-send
// file mentions complete against it, since the session a message will reach
// may not exist yet.
func (s *Service) Workspace(ctx context.Context, slug string) (string, error) {
	row, err := s.lookup(slug)
	if err != nil {
		return "", err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return "", err
	}
	m, err := s.manifest(h)
	if err != nil {
		return "", err
	}
	return s.workspaceFor(m, h), nil
}

// workspaceFor picks the repository a new paddler session starts in: the
// charter's default, else its first workspace, else the repository holding the
// paddler's home. The UI's paddlerRepo mirrors it.
func (s *Service) workspaceFor(m Manifest, h home) string {
	repo := m.DefaultRepo
	if repo == "" && len(m.Workspaces) > 0 {
		repo = m.Workspaces[0]
	}
	if repo == "" {
		repo = h.repo
	}
	return repo
}

// seedNote is the context a replacement for closed session sessionID starts
// with: the summary of its last completed compaction, the transcript after
// it (the most recent seedTailChars), and where the full transcript is. It
// never includes text from before that compaction.
func seedNote(st *store.Store, sessionID string) (string, error) {
	log, err := eventlog.New(sessionID, st, 0)
	if err != nil {
		return "", err
	}
	events, err := log.FullHistory()
	if err != nil {
		return "", err
	}
	summary, start := "", 0
	for i, e := range events {
		if e.Event.Kind != "compaction" {
			continue
		}
		var c struct{ Status, Summary string }
		if json.Unmarshal(e.Event.Payload, &c) == nil && (c.Status == "done" || c.Status == "completed") {
			summary, start = c.Summary, i+1
		}
	}
	var turns []string
	for _, e := range events[start:] {
		var p struct{ Text string }
		role := ""
		switch e.Event.Kind {
		case "user_message":
			role = "User"
		case "message_chunk":
			role = "You"
		default:
			continue
		}
		if json.Unmarshal(e.Event.Payload, &p) != nil || strings.TrimSpace(p.Text) == "" {
			continue
		}
		prefix := role + ": "
		if n := len(turns); n > 0 && role == "You" && strings.HasPrefix(turns[n-1], prefix) {
			turns[n-1] += p.Text
			continue
		}
		turns = append(turns, prefix+p.Text)
	}
	tail := strings.Join(turns, "\n\n")
	truncated := false
	if len(tail) > seedTailChars {
		tail = tail[len(tail)-seedTailChars:]
		if i := strings.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		}
		truncated = true
	}
	if summary == "" && tail == "" {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### Continuing an earlier session\n\nThis conversation thread was held by an earlier session of this paddler (Tandem session %s), which could not be reloaded. What follows is what it knew; its full transcript stays in Tandem's history under that session ID.", sessionID)
	if summary != "" {
		b.WriteString("\n\n#### Summary of the conversation so far\n\n" + summary)
	}
	if tail != "" {
		b.WriteString("\n\n#### Transcript since then")
		if truncated {
			b.WriteString(" (most recent part only)")
		}
		b.WriteString("\n\n" + tail)
	}
	return b.String(), nil
}

// Run closes thread sessions of per-thread paddlers that have been idle for
// threadIdleClose, after a memory flush, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(threadSweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepThreads(ctx)
		}
	}
}

func (s *Service) sweepThreads(ctx context.Context) {
	rows, err := s.opts.Store.Paddlers()
	if err != nil {
		slog.Error("paddler thread sweep failed", "error", err)
		return
	}
	for _, row := range rows {
		if row.Status == archived {
			continue
		}
		held, err := s.opts.Store.PaddlerThreadSessions(row.Slug)
		if err != nil {
			slog.Error("paddler thread sweep failed", "paddler", row.Slug, "error", err)
			continue
		}
		for _, t := range held {
			agent := s.opts.Sessions.Get(t.Session)
			if agent == nil || agent.ID == row.PrimarySession || !agent.IdleForRotation() || time.Since(agent.LastActivity()) < threadIdleClose {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			s.retireThreadSession(ctx, row.Slug, agent)
		}
	}
}

// retireThreadSession saves an idle thread session's memory and closes it.
func (s *Service) retireThreadSession(ctx context.Context, slug string, agent *session.Session) {
	log := slog.With("paddler", slug, "session_id", agent.ID)
	if err := flush(ctx, agent); err != nil {
		if errors.Is(err, session.ErrNotIdleForRotation) {
			return
		}
		log.Warn("paddler memory flush failed; closing the idle thread session anyway", "error", err)
		_ = s.audit(slug, agent.ID, "flush_failed", err.Error())
	}
	if err := s.close(context.WithoutCancel(ctx), agent.ID); err != nil {
		log.Error("idle paddler thread session could not be closed", "error", err)
		return
	}
	_ = s.audit(slug, "user", "thread_session_closed", agent.ID)
	log.Info("idle paddler thread session closed", "idle_for", time.Since(agent.LastActivity()).Round(time.Minute))
	s.changed()
}
