package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/newreposession"
	"github.com/aiguy110/tandem/internal/progress"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

var newSessionCommands = commands{
	// Answering may scan the project roots.
	"new_repo_session_targets":  {run: (*connection).sendNewRepoSessionTargets, background: true, parallelForward: true},
	"spawn_new_repo_session":    {run: (*connection).handleSpawnNewRepoSession, remoteTimeout: spawnTimeout, logReceipt: true},
	"spawn_new_paddler_session": {run: (*connection).handleSpawnNewPaddlerSession, remoteTimeout: spawnTimeout, logReceipt: true},
}

// `@new-repo-session:<host>/<repo>[:<profile>][/<name>]` in a user prompt spawns a
// fresh worktree agent before the prompt is recorded, and
// `@new-paddler-session:<host>/<paddler>[/<name>]` a fresh session of a
// standing paddler; each reference is rewritten to the new agent's
// `@session:` reference, and the two agents are linked
// (docs/agent-messaging.md, "Spawning agents from a prompt").

// newRepoSessionSpawnTimeout bounds every spawn one prompt asks for; a spawn may
// install the agent runtime first.
const newRepoSessionSpawnTimeout = 10 * time.Minute

// newRepoSessionSpawner is the registry's new-repo-session spawn; optional so test
// backends need not implement it.
type newRepoSessionSpawner interface {
	SpawnNewRepoSession(ctx context.Context, repo, profileID, name string) (*session.Session, *store.Profile, error)
}

// newRepoSessionMessaging is what the prompt path needs from agent messaging to
// resolve a reference's host and link the spawned agent.
type newRepoSessionMessaging interface {
	MatchHost(sel string) (nodeID string, local bool, err error)
	CallHost(ctx context.Context, nodeID string, payload map[string]any) (json.RawMessage, error)
	SessionRef(host, sessionID, name string) string
	LinkSpawned(ctx context.Context, sess *session.Session, host, sessionID, name, paddler string)
}

// accessLevels reports this daemon's access policy for a federation origin.
type accessLevels interface {
	AccessLevelFor(hostID string) federation.Level
}

// originIsAdmin reports whether federation origin has admin access here.
func (h *Handler) originIsAdmin(origin string) bool {
	levels, ok := h.opts.Federation.(accessLevels)
	return ok && levels.AccessLevelFor(origin) >= federation.LevelAdmin
}

var agentNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type newRepoSessionRepo struct {
	Slug string `json:"slug"`
	Path string `json:"path"`
	Name string `json:"name"`
}

type newRepoSessionProfile struct {
	Slug    string        `json:"slug"`
	Profile store.Profile `json:"profile"`
}

// newRepoSessionTargets is what an `@new-repo-session:` reference may name on
// one host, with the slugs the daemon resolves (docs/agent-messaging.md).
//
//ts:export
type newRepoSessionTargets struct {
	Repos           []newRepoSessionRepo    `json:"repos" ts:"nonnull"`
	Profiles        []newRepoSessionProfile `json:"profiles" ts:"nonnull"`
	RecentByProject map[string][]string     `json:"recentByProject" ts:"nonnull"`
}

// newRepoSessionTargets lists what a reference may name on this host: the spawn
// palette's repositories and every profile, each with its slug.
func (h *Handler) newRepoSessionTargets() (newRepoSessionTargets, error) {
	dirs, loaded, _ := h.cachedDirs()
	if !loaded {
		var err error
		if dirs, err = h.refreshDirs("new_repo_session_targets", nil); err != nil {
			return newRepoSessionTargets{}, err
		}
	}
	catalog, ok := h.opts.Registry.(profileCatalog)
	if !ok {
		return newRepoSessionTargets{}, errors.New("profile listing unavailable")
	}
	profiles, recent, err := catalog.ListAllProfiles()
	if err != nil {
		return newRepoSessionTargets{}, err
	}
	if recent == nil {
		recent = map[string][]string{}
	}
	paths := make([]string, len(dirs))
	for i, d := range dirs {
		paths[i] = d.Path
	}
	repoSlugs := newreposession.RepoSlugs(paths)
	out := newRepoSessionTargets{Repos: make([]newRepoSessionRepo, 0, len(dirs)), Profiles: make([]newRepoSessionProfile, 0, len(profiles)), RecentByProject: recent}
	for _, d := range dirs {
		out.Repos = append(out.Repos, newRepoSessionRepo{Slug: repoSlugs[d.Path], Path: d.Path, Name: d.Name})
	}
	profileSlugs := newreposession.ProfileSlugs(profiles)
	for _, p := range profiles {
		out.Profiles = append(out.Profiles, newRepoSessionProfile{Slug: profileSlugs[p.ID], Profile: p})
	}
	sort.SliceStable(out.Profiles, func(i, j int) bool { return out.Profiles[i].Slug < out.Profiles[j].Slug })
	return out, nil
}

func (c *connection) sendNewRepoSessionTargets(m clientMessage) {
	targets, err := c.server.newRepoSessionTargets()
	if err != nil {
		slog.Warn("new-repo-session target listing failed", "error", err)
		c.send(newRepoSessionTargetsMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.send(newRepoSessionTargetsMessage{reply: replyTo(m), newRepoSessionTargets: &targets})
}

// newRepoSessionSpawned describes one agent a reference spawned.
type newRepoSessionSpawned struct {
	SessionID   string `json:"sessionId"`
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	RepoSlug    string `json:"repoSlug"`
	ProfileName string `json:"profileName,omitempty"`
	// Paddler is the slug of the paddler a new-paddler-session reference
	// started a session of ("" for a new-repo-session reference).
	Paddler string `json:"paddler,omitempty"`
}

// newPaddlerSessionSpawner starts a session of a paddler for a prompt
// mention; optional so test backends need not implement it.
type newPaddlerSessionSpawner interface {
	SpawnMentioned(ctx context.Context, slug, name string) (*session.Session, error)
}

// spawnNewPaddlerSession starts the paddler session a reference names on
// this host.
func (h *Handler) spawnNewPaddlerSession(ctx context.Context, slug, name string) (newRepoSessionSpawned, error) {
	spawner, ok := h.opts.Paddlers.(newPaddlerSessionSpawner)
	if !ok {
		return newRepoSessionSpawned{}, errors.New("this host cannot start paddler sessions for @new-paddler-session: references")
	}
	if name != "" && !agentNamePattern.MatchString(name) {
		return newRepoSessionSpawned{}, fmt.Errorf("agent name %q must match [A-Za-z0-9][A-Za-z0-9._-]*", name)
	}
	log := slog.With("paddler", slug, "name", name)
	log.Info("starting paddler session for @new-paddler-session: reference")
	started := time.Now()
	sess, err := spawner.SpawnMentioned(ctx, strings.ToLower(slug), name)
	if err != nil {
		log.Warn("@new-paddler-session: spawn failed", "error", err, "elapsed_ms", time.Since(started).Milliseconds())
		return newRepoSessionSpawned{}, err
	}
	out := newRepoSessionSpawned{SessionID: sess.ID, Name: sess.DisplayName(), Repo: sess.Spec.Workspace.Repo, Paddler: sess.Spec.Paddler.Slug}
	log.Info("@new-paddler-session: session started", "session_id", sess.ID, "elapsed_ms", time.Since(started).Milliseconds())
	if h.opts.Federation != nil {
		h.broadcastAgents()
	}
	return out, nil
}

// mentionSource is who asked for a spawn a prompt on another host names: the
// session it was sent to, or the user when that host does not say.
func mentionSource(m clientMessage) lineage.Source {
	if m.From == nil || m.From.Agent == "" {
		return lineage.Source{Kind: lineage.User}
	}
	return lineage.Source{Kind: lineage.Mention, Host: m.FederationOrigin, Agent: m.From.Agent, Session: m.From.Agent, Name: m.From.Name}
}

func (c *connection) handleSpawnNewPaddlerSession(m clientMessage) {
	ctx, cancel := context.WithTimeout(lineage.With(context.Background(), mentionSource(m)), newRepoSessionSpawnTimeout)
	defer cancel()
	spawned, err := c.server.spawnNewPaddlerSession(ctx, m.Slug, m.Name)
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.sendHost(hostMessage{"t": "new_paddler_session_spawned", "sessionId": spawned.SessionID, "name": spawned.Name, "repo": spawned.Repo, "paddler": spawned.Paddler}.answering(m.CorrID))
}

// describeProfile is a profile's full launch settings, as the spawn palette's
// profile picker shows them.
func describeProfile(p store.Profile, snapshots map[string]string) string {
	var parts []string
	launcher := p.Agent
	if p.Harness != "" && p.Harness != p.Agent {
		launcher = strings.Trim(p.Agent+"/"+p.Harness, "/")
	}
	for _, part := range []string{launcher, p.Model, effortLabel(p.Effort), p.Permission} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if p.SnapshotID != "" {
		parts = append(parts, "browser profile "+firstNonEmptyString(snapshots[p.SnapshotID], p.SnapshotID))
	}
	if len(parts) == 0 {
		return p.Name
	}
	return p.Name + " (" + strings.Join(parts, ", ") + ")"
}

func effortLabel(effort string) string {
	if effort == "" {
		return ""
	}
	return effort + " effort"
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// spawnNewRepoSession spawns the agent a reference names on this host, resolving
// the repository and profile slugs here.
func (h *Handler) spawnNewRepoSession(ctx context.Context, repoSlug, profileSlug, name string) (newRepoSessionSpawned, error) {
	spawner, ok := h.opts.Registry.(newRepoSessionSpawner)
	if !ok {
		return newRepoSessionSpawned{}, errors.New("this host cannot spawn agents for @new-repo-session: references")
	}
	if name != "" && !agentNamePattern.MatchString(name) {
		return newRepoSessionSpawned{}, fmt.Errorf("agent name %q must match [A-Za-z0-9][A-Za-z0-9._-]*", name)
	}
	targets, err := h.newRepoSessionTargets()
	if err != nil {
		return newRepoSessionSpawned{}, err
	}
	var repo *newRepoSessionRepo
	for i := range targets.Repos {
		if strings.EqualFold(targets.Repos[i].Slug, repoSlug) {
			repo = &targets.Repos[i]
			break
		}
	}
	if repo == nil {
		slugs := make([]string, len(targets.Repos))
		for i, r := range targets.Repos {
			slugs[i] = r.Slug
		}
		sort.Strings(slugs)
		return newRepoSessionSpawned{}, fmt.Errorf("unknown repository %q on this host; choose one of: %s", repoSlug, strings.Join(slugs, ", "))
	}
	profileID := ""
	if profileSlug != "" {
		for _, p := range targets.Profiles {
			if strings.EqualFold(p.Slug, profileSlug) {
				profileID = p.Profile.ID
				break
			}
		}
		if profileID == "" {
			snapshots := map[string]string{}
			if snaps, err := h.opts.Registry.ListSnapshots(); err == nil {
				for _, s := range snaps {
					snapshots[s.ID] = s.Name
				}
			}
			rows := make([]string, len(targets.Profiles))
			for i, p := range targets.Profiles {
				rows[i] = "\n- " + p.Slug + ": " + describeProfile(p.Profile, snapshots)
			}
			return newRepoSessionSpawned{}, fmt.Errorf("unknown profile %q on this host; choose one of:%s", profileSlug, strings.Join(rows, ""))
		}
	}
	log := slog.With("repo", repo.Path, "repo_slug", repo.Slug, "profile_id", profileID, "name", name)
	log.Info("spawning agent for @new-repo-session: reference")
	started := time.Now()
	sess, profile, err := spawner.SpawnNewRepoSession(ctx, repo.Path, profileID, name)
	if err != nil {
		log.Warn("@new-repo-session: spawn failed", "error", err, "elapsed_ms", time.Since(started).Milliseconds())
		return newRepoSessionSpawned{}, err
	}
	out := newRepoSessionSpawned{SessionID: sess.ID, Name: sess.DisplayName(), Repo: repo.Path, RepoSlug: repo.Slug}
	if profile != nil {
		out.ProfileName = profile.Name
	}
	log.Info("@new-repo-session: agent spawned", "session_id", sess.ID, "profile", out.ProfileName, "elapsed_ms", time.Since(started).Milliseconds())
	if h.opts.Federation != nil {
		h.broadcastAgents()
	}
	h.broadcastProfiles("spawn_new_repo_session")
	return out, nil
}

func (c *connection) handleSpawnNewRepoSession(m clientMessage) {
	ctx, cancel := context.WithTimeout(lineage.With(context.Background(), mentionSource(m)), newRepoSessionSpawnTimeout)
	defer cancel()
	spawned, err := c.server.spawnNewRepoSession(ctx, m.Repo, m.Profile, m.Name)
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.sendHost(hostMessage{"t": "new_repo_session_spawned", "sessionId": spawned.SessionID, "name": spawned.Name, "repo": spawned.Repo, "repoSlug": spawned.RepoSlug, "profileName": spawned.ProfileName}.answering(m.CorrID))
}

// spawnedNewRepoSession is one agent spawned for a prompt, kept so a failed
// prompt can close it again.
type spawnedNewRepoSession struct {
	newRepoSessionSpawned
	host  string
	local bool
	ref   string
}

// resolveNewRepoSessions spawns an agent for every distinct `@new-repo-session:`
// reference in blocks' text and annotation comments, links each to sess, and
// returns blocks with each reference replaced by the new agent's `@session:`
// reference. It is all-or-nothing: when any spawn fails, the ones already made
// are closed. origin is the federation origin of a relayed prompt ("" for this
// host's own browsers); a relayed prompt may only spawn with admin access here.
// Spawn phases are reported to ctx's progress reporter.
func (h *Handler) resolveNewRepoSessions(ctx context.Context, sess *session.Session, origin string, blocks []agentadapter.PromptBlock) ([]agentadapter.PromptBlock, []spawnedNewRepoSession, error) {
	var tokens []newreposession.Token
	seen := map[string]bool{}
	for i := range blocks {
		text := userText(&blocks[i])
		if text == nil || !newreposession.Mentioned(*text) {
			continue
		}
		for _, t := range newreposession.Parse(*text) {
			if !seen[t.Key()] {
				seen[t.Key()] = true
				tokens = append(tokens, t)
			}
		}
	}
	if len(tokens) == 0 {
		return blocks, nil, nil
	}
	log := slog.With("session_id", sess.ID, "references", len(tokens), "origin", origin)
	msgr, ok := h.opts.Messaging.(newRepoSessionMessaging)
	if !ok {
		return nil, nil, errors.New("spawning agents from a prompt needs agent messaging, which is unavailable on this host")
	}
	if origin != "" {
		if !h.originIsAdmin(origin) {
			log.Warn("prompt spawn references refused for relayed prompt without admin access")
			return nil, nil, fmt.Errorf("spawning agents from a prompt needs admin access on this host, which %s lacks", origin)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, newRepoSessionSpawnTimeout)
	defer cancel()
	from := messaging.Address{Agent: sess.ID, Name: sess.DisplayName()}
	ctx = lineage.With(ctx, lineage.Source{Kind: lineage.Mention, Agent: from.Agent, Session: from.Agent, Name: from.Name})
	log.Info("resolving prompt spawn references")
	var spawned []spawnedNewRepoSession
	refs := map[string]string{}
	for i, t := range tokens {
		label := firstNonEmptyString(t.Name, t.Repo, t.Paddler)
		if len(tokens) > 1 {
			label = fmt.Sprintf("%s (%d of %d)", label, i+1, len(tokens))
		}
		progress.Report(ctx, "Spawning "+label+" on "+t.Host+"…")
		// Phases of the spawn itself name the agent they belong to.
		spawnCtx := progress.With(ctx, func(phase string) { progress.Report(ctx, label+": "+phase) })
		agent, err := h.spawnForToken(spawnCtx, msgr, t, from)
		if err != nil {
			log.Warn("prompt spawn reference failed; closing agents spawned for this prompt", "reference", t.Raw, "error", err, "rollback", len(spawned))
			h.closeNewRepoSessions(msgr, spawned)
			return nil, nil, fmt.Errorf("%s: %w", t.Raw, err)
		}
		agent.ref = msgr.SessionRef(agent.host, agent.SessionID, agent.Name)
		spawned = append(spawned, agent)
		refs[t.Key()] = agent.ref
	}
	out := append([]agentadapter.PromptBlock(nil), blocks...)
	for i := range out {
		text := userText(&out[i])
		if text == nil || !newreposession.Mentioned(*text) {
			continue
		}
		var b strings.Builder
		last := 0
		for _, t := range newreposession.Parse(*text) {
			b.WriteString((*text)[last:t.Start])
			b.WriteString(refs[t.Key()])
			last = t.End
		}
		b.WriteString((*text)[last:])
		*text = b.String()
	}
	progress.Report(ctx, "Linking new agents…")
	for _, agent := range spawned {
		msgr.LinkSpawned(ctx, sess, agent.host, agent.SessionID, agent.Name, agent.Paddler)
		if agent.Paddler != "" {
			sess.NoteSpawnedPaddlerMention(agent.ref, agent.Paddler)
			continue
		}
		sess.NoteSpawnedMention(agent.ref, agent.RepoSlug+" ("+agent.Repo+")", agent.ProfileName)
	}
	log.Info("prompt spawn references resolved", "spawned", len(spawned))
	return out, spawned, nil
}

// ResolveQuickSendSpawns resolves a quick send's spawn references for sess,
// the paddler session it is delivered to, as a prompt typed on this host
// would. rollback closes the agents it spawned; nil when there are none.
func (h *Handler) ResolveQuickSendSpawns(ctx context.Context, sess *session.Session, blocks []agentadapter.PromptBlock) ([]agentadapter.PromptBlock, func(), error) {
	out, spawned, err := h.resolveNewRepoSessions(ctx, sess, "", blocks)
	if err != nil || len(spawned) == 0 {
		return out, nil, err
	}
	return out, func() {
		if msgr, ok := h.opts.Messaging.(newRepoSessionMessaging); ok {
			h.closeNewRepoSessions(msgr, spawned)
		}
	}, nil
}

// userText returns the user-typed text of a prompt block that may hold
// references: a text block's text or an annotation's comment.
func userText(b *agentadapter.PromptBlock) *string {
	switch b.Type {
	case "text":
		return &b.Text
	case "quote":
		return &b.Comment
	}
	return nil
}

// spawnForToken spawns the agent one reference names, on this host or
// through federation on the host it names. from is the prompted session.
func (h *Handler) spawnForToken(ctx context.Context, msgr newRepoSessionMessaging, t newreposession.Token, from messaging.Address) (spawnedNewRepoSession, error) {
	nodeID, local, err := msgr.MatchHost(t.Host)
	if err != nil {
		return spawnedNewRepoSession{}, err
	}
	if local {
		var agent newRepoSessionSpawned
		if t.Paddler != "" {
			agent, err = h.spawnNewPaddlerSession(ctx, t.Paddler, t.Name)
		} else {
			agent, err = h.spawnNewRepoSession(ctx, t.Repo, t.Profile, t.Name)
		}
		return spawnedNewRepoSession{newRepoSessionSpawned: agent, host: nodeID, local: true}, err
	}
	request := map[string]any{"t": "spawn_new_repo_session", "repo": t.Repo, "profile": t.Profile, "name": t.Name, "corrId": "new-repo-session"}
	wantReply, prefix := "new_repo_session_spawned", newreposession.Prefix
	if t.Paddler != "" {
		prefix = newreposession.PaddlerPrefix
		request = map[string]any{"t": "spawn_new_paddler_session", "slug": t.Paddler, "name": t.Name, "corrId": "new-paddler-session"}
		wantReply = "new_paddler_session_spawned"
	}
	request["from"] = from
	slog.Info("requesting prompt reference spawn on remote host", "host", nodeID, "request", request["t"], "repo_slug", t.Repo, "profile_slug", t.Profile, "paddler", t.Paddler, "name", t.Name)
	progress.Report(ctx, "Waiting for host "+t.Host+" to spawn the agent…")
	raw, err := msgr.CallHost(ctx, nodeID, request)
	if err != nil {
		return spawnedNewRepoSession{}, err
	}
	var reply struct {
		T     string `json:"t"`
		Error string `json:"error"`
		newRepoSessionSpawned
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return spawnedNewRepoSession{}, fmt.Errorf("invalid reply from host %s: %w", nodeID, err)
	}
	if reply.Error != "" {
		return spawnedNewRepoSession{}, fmt.Errorf("host %s: %s", t.Host, reply.Error)
	}
	if reply.T != wantReply || reply.SessionID == "" {
		return spawnedNewRepoSession{}, fmt.Errorf("host %s does not support %s references", t.Host, prefix)
	}
	return spawnedNewRepoSession{newRepoSessionSpawned: reply.newRepoSessionSpawned, host: nodeID}, nil
}

// closeNewRepoSessions closes agents spawned for a prompt that then failed,
// deleting their worktrees: nothing has used them yet.
func (h *Handler) closeNewRepoSessions(msgr newRepoSessionMessaging, agents []spawnedNewRepoSession) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, agent := range agents {
		log := slog.With("host", agent.host, "spawned_session_id", agent.SessionID)
		if agent.local {
			closed, err := h.opts.Registry.Close(ctx, agent.SessionID, true, true, false)
			if err != nil || !closed {
				log.Warn("closing @new-repo-session: agent after failed prompt failed", "closed", closed, "error", err)
				continue
			}
			h.broadcastClosed(agent.SessionID)
			log.Info("closed @new-repo-session: agent after failed prompt")
			continue
		}
		raw, err := msgr.CallHost(ctx, agent.host, map[string]any{"t": "close_agent", "sessionId": agent.SessionID, "force": true, "deleteWorktree": true, "corrId": "new-repo-session-rollback"})
		var reply struct {
			Error string `json:"error"`
		}
		if err == nil {
			_ = json.Unmarshal(raw, &reply)
		}
		if err != nil || reply.Error != "" {
			log.Warn("closing remote @new-repo-session: agent after failed prompt failed", "error", err, "reply_error", reply.Error)
			continue
		}
		log.Info("closed remote @new-repo-session: agent after failed prompt")
	}
	if h.opts.Federation != nil && len(agents) > 0 {
		h.broadcastAgents()
	}
}
