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
	"github.com/aiguy110/tandem/internal/repoagent"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

// `@repo-agent:<host>/<repo>[:<profile>][/<name>]` in a user prompt spawns a
// fresh worktree agent before the prompt is recorded, rewrites the reference
// to the new agent's `@agent:` reference, and links the two agents
// (docs/agent-messaging.md, "Spawning agents from a prompt").

// repoAgentSpawnTimeout bounds every spawn one prompt asks for; a spawn may
// install the agent runtime first.
const repoAgentSpawnTimeout = 10 * time.Minute

// repoAgentSpawner is the registry's repo-agent spawn; optional so test
// backends need not implement it.
type repoAgentSpawner interface {
	SpawnRepoAgent(ctx context.Context, repo, profileID, name string) (*session.Session, *store.Profile, error)
}

// repoAgentMessaging is what the prompt path needs from agent messaging to
// resolve a reference's host and link the spawned agent.
type repoAgentMessaging interface {
	MatchHost(sel string) (nodeID string, local bool, err error)
	CallHost(ctx context.Context, nodeID string, payload map[string]any) (json.RawMessage, error)
	AgentRef(host, sessionID, name string) string
	LinkSpawned(ctx context.Context, sess *session.Session, host, sessionID, name string)
}

// accessLevels reports this daemon's access policy for a federation origin.
type accessLevels interface {
	AccessLevelFor(hostID string) federation.Level
}

var agentNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type repoAgentRepo struct {
	Slug string `json:"slug"`
	Path string `json:"path"`
	Name string `json:"name"`
}

type repoAgentProfile struct {
	Slug    string        `json:"slug"`
	Profile store.Profile `json:"profile"`
}

type repoAgentTargets struct {
	Repos           []repoAgentRepo     `json:"repos"`
	Profiles        []repoAgentProfile  `json:"profiles"`
	RecentByProject map[string][]string `json:"recentByProject"`
}

// repoAgentTargets lists what a reference may name on this host: the spawn
// palette's repositories and every profile, each with its slug.
func (h *Handler) repoAgentTargets() (repoAgentTargets, error) {
	dirs, loaded, _ := h.cachedDirs()
	if !loaded {
		var err error
		if dirs, err = h.refreshDirs("repo_agent_targets", nil); err != nil {
			return repoAgentTargets{}, err
		}
	}
	catalog, ok := h.opts.Registry.(profileCatalog)
	if !ok {
		return repoAgentTargets{}, errors.New("profile listing unavailable")
	}
	profiles, recent, err := catalog.ListAllProfiles()
	if err != nil {
		return repoAgentTargets{}, err
	}
	if recent == nil {
		recent = map[string][]string{}
	}
	paths := make([]string, len(dirs))
	for i, d := range dirs {
		paths[i] = d.Path
	}
	repoSlugs := repoagent.RepoSlugs(paths)
	out := repoAgentTargets{Repos: make([]repoAgentRepo, 0, len(dirs)), Profiles: make([]repoAgentProfile, 0, len(profiles)), RecentByProject: recent}
	for _, d := range dirs {
		out.Repos = append(out.Repos, repoAgentRepo{Slug: repoSlugs[d.Path], Path: d.Path, Name: d.Name})
	}
	profileSlugs := repoagent.ProfileSlugs(profiles)
	for _, p := range profiles {
		out.Profiles = append(out.Profiles, repoAgentProfile{Slug: profileSlugs[p.ID], Profile: p})
	}
	sort.SliceStable(out.Profiles, func(i, j int) bool { return out.Profiles[i].Slug < out.Profiles[j].Slug })
	return out, nil
}

func (c *connection) sendRepoAgentTargets(m clientMessage) {
	targets, err := c.server.repoAgentTargets()
	if err != nil {
		slog.Warn("repo-agent target listing failed", "error", err)
		c.send(withCorr(map[string]any{"t": "repo_agent_targets", "error": err.Error()}, m.CorrID))
		return
	}
	c.send(withCorr(map[string]any{"t": "repo_agent_targets", "repos": targets.Repos, "profiles": targets.Profiles, "recentByProject": targets.RecentByProject}, m.CorrID))
}

// repoAgentSpawned describes one agent a reference spawned.
type repoAgentSpawned struct {
	SessionID   string `json:"sessionId"`
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	RepoSlug    string `json:"repoSlug"`
	ProfileName string `json:"profileName,omitempty"`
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

// spawnRepoAgent spawns the agent a reference names on this host, resolving
// the repository and profile slugs here.
func (h *Handler) spawnRepoAgent(ctx context.Context, repoSlug, profileSlug, name string) (repoAgentSpawned, error) {
	spawner, ok := h.opts.Registry.(repoAgentSpawner)
	if !ok {
		return repoAgentSpawned{}, errors.New("this host cannot spawn agents for @repo-agent: references")
	}
	if name != "" && !agentNamePattern.MatchString(name) {
		return repoAgentSpawned{}, fmt.Errorf("agent name %q must match [A-Za-z0-9][A-Za-z0-9._-]*", name)
	}
	targets, err := h.repoAgentTargets()
	if err != nil {
		return repoAgentSpawned{}, err
	}
	var repo *repoAgentRepo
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
		return repoAgentSpawned{}, fmt.Errorf("unknown repository %q on this host; choose one of: %s", repoSlug, strings.Join(slugs, ", "))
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
			return repoAgentSpawned{}, fmt.Errorf("unknown profile %q on this host; choose one of:%s", profileSlug, strings.Join(rows, ""))
		}
	}
	log := slog.With("repo", repo.Path, "repo_slug", repo.Slug, "profile_id", profileID, "name", name)
	log.Info("spawning agent for @repo-agent: reference")
	started := time.Now()
	sess, profile, err := spawner.SpawnRepoAgent(ctx, repo.Path, profileID, name)
	if err != nil {
		log.Warn("@repo-agent: spawn failed", "error", err, "elapsed_ms", time.Since(started).Milliseconds())
		return repoAgentSpawned{}, err
	}
	out := repoAgentSpawned{SessionID: sess.ID, Name: sess.DisplayName(), Repo: repo.Path, RepoSlug: repo.Slug}
	if profile != nil {
		out.ProfileName = profile.Name
	}
	log.Info("@repo-agent: agent spawned", "session_id", sess.ID, "profile", out.ProfileName, "elapsed_ms", time.Since(started).Milliseconds())
	if h.opts.Federation != nil {
		h.broadcastAgents()
	}
	h.broadcastProfiles("spawn_repo_agent")
	return out, nil
}

func (c *connection) handleSpawnRepoAgent(m clientMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), repoAgentSpawnTimeout)
	defer cancel()
	spawned, err := c.server.spawnRepoAgent(ctx, m.Repo, m.Profile, m.Name)
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.send(withCorr(map[string]any{"t": "repo_agent_spawned", "sessionId": spawned.SessionID, "name": spawned.Name, "repo": spawned.Repo, "repoSlug": spawned.RepoSlug, "profileName": spawned.ProfileName}, m.CorrID))
}

// spawnedRepoAgent is one agent spawned for a prompt, kept so a failed
// prompt can close it again.
type spawnedRepoAgent struct {
	repoAgentSpawned
	host  string
	local bool
	ref   string
}

// resolveRepoAgents spawns an agent for every distinct `@repo-agent:`
// reference in blocks' text and annotation comments, links each to sess, and
// returns blocks with each reference replaced by the new agent's `@agent:`
// reference. It is all-or-nothing: when any spawn fails, the ones already made
// are closed. origin is the federation origin of a relayed prompt ("" for this
// host's own browsers); a relayed prompt may only spawn with admin access here.
func (h *Handler) resolveRepoAgents(sess *session.Session, origin string, blocks []agentadapter.PromptBlock) ([]agentadapter.PromptBlock, []spawnedRepoAgent, error) {
	var tokens []repoagent.Token
	seen := map[string]bool{}
	for i := range blocks {
		text := userText(&blocks[i])
		if text == nil || !strings.Contains(*text, repoagent.Prefix) {
			continue
		}
		for _, t := range repoagent.Parse(*text) {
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
	msgr, ok := h.opts.Messaging.(repoAgentMessaging)
	if !ok {
		return nil, nil, errors.New("@repo-agent: needs agent messaging, which is unavailable on this host")
	}
	if origin != "" {
		levels, ok := h.opts.Federation.(accessLevels)
		if !ok || levels.AccessLevelFor(origin) < federation.LevelAdmin {
			log.Warn("@repo-agent: refused for relayed prompt without admin access")
			return nil, nil, fmt.Errorf("@repo-agent: needs admin access on this host, which %s lacks", origin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), repoAgentSpawnTimeout)
	defer cancel()
	log.Info("resolving @repo-agent: references")
	var spawned []spawnedRepoAgent
	refs := map[string]string{}
	for _, t := range tokens {
		agent, err := h.spawnForToken(ctx, msgr, t)
		if err != nil {
			log.Warn("@repo-agent: reference failed; closing agents spawned for this prompt", "reference", t.Raw, "error", err, "rollback", len(spawned))
			h.closeRepoAgents(msgr, spawned)
			return nil, nil, fmt.Errorf("%s: %w", t.Raw, err)
		}
		agent.ref = msgr.AgentRef(agent.host, agent.SessionID, agent.Name)
		spawned = append(spawned, agent)
		refs[t.Key()] = agent.ref
	}
	out := append([]agentadapter.PromptBlock(nil), blocks...)
	for i := range out {
		text := userText(&out[i])
		if text == nil || !strings.Contains(*text, repoagent.Prefix) {
			continue
		}
		var b strings.Builder
		last := 0
		for _, t := range repoagent.Parse(*text) {
			b.WriteString((*text)[last:t.Start])
			b.WriteString(refs[t.Key()])
			last = t.End
		}
		b.WriteString((*text)[last:])
		*text = b.String()
	}
	for _, agent := range spawned {
		msgr.LinkSpawned(ctx, sess, agent.host, agent.SessionID, agent.Name)
		sess.NoteSpawnedMention(agent.ref, agent.RepoSlug+" ("+agent.Repo+")", agent.ProfileName)
	}
	log.Info("@repo-agent: references resolved", "spawned", len(spawned))
	return out, spawned, nil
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
// through federation on the host it names.
func (h *Handler) spawnForToken(ctx context.Context, msgr repoAgentMessaging, t repoagent.Token) (spawnedRepoAgent, error) {
	nodeID, local, err := msgr.MatchHost(t.Host)
	if err != nil {
		return spawnedRepoAgent{}, err
	}
	if local {
		agent, err := h.spawnRepoAgent(ctx, t.Repo, t.Profile, t.Name)
		return spawnedRepoAgent{repoAgentSpawned: agent, host: nodeID, local: true}, err
	}
	slog.Info("requesting @repo-agent: spawn on remote host", "host", nodeID, "repo_slug", t.Repo, "profile_slug", t.Profile, "name", t.Name)
	raw, err := msgr.CallHost(ctx, nodeID, map[string]any{"t": "spawn_repo_agent", "repo": t.Repo, "profile": t.Profile, "name": t.Name, "corrId": "repo-agent"})
	if err != nil {
		return spawnedRepoAgent{}, err
	}
	var reply struct {
		T     string `json:"t"`
		Error string `json:"error"`
		repoAgentSpawned
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return spawnedRepoAgent{}, fmt.Errorf("invalid reply from host %s: %w", nodeID, err)
	}
	if reply.Error != "" {
		return spawnedRepoAgent{}, fmt.Errorf("host %s: %s", t.Host, reply.Error)
	}
	if reply.T != "repo_agent_spawned" || reply.SessionID == "" {
		return spawnedRepoAgent{}, fmt.Errorf("host %s does not support @repo-agent: references", t.Host)
	}
	return spawnedRepoAgent{repoAgentSpawned: reply.repoAgentSpawned, host: nodeID}, nil
}

// closeRepoAgents closes agents spawned for a prompt that then failed,
// deleting their worktrees: nothing has used them yet.
func (h *Handler) closeRepoAgents(msgr repoAgentMessaging, agents []spawnedRepoAgent) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, agent := range agents {
		log := slog.With("host", agent.host, "spawned_session_id", agent.SessionID)
		if agent.local {
			closed, err := h.opts.Registry.Close(ctx, agent.SessionID, true, true, false)
			if err != nil || !closed {
				log.Warn("closing @repo-agent: agent after failed prompt failed", "closed", closed, "error", err)
				continue
			}
			h.broadcastClosed(agent.SessionID)
			log.Info("closed @repo-agent: agent after failed prompt")
			continue
		}
		raw, err := msgr.CallHost(ctx, agent.host, map[string]any{"t": "close_agent", "sessionId": agent.SessionID, "force": true, "deleteWorktree": true, "corrId": "repo-agent-rollback"})
		var reply struct {
			Error string `json:"error"`
		}
		if err == nil {
			_ = json.Unmarshal(raw, &reply)
		}
		if err != nil || reply.Error != "" {
			log.Warn("closing remote @repo-agent: agent after failed prompt failed", "error", err, "reply_error", reply.Error)
			continue
		}
		log.Info("closed remote @repo-agent: agent after failed prompt")
	}
	if h.opts.Federation != nil && len(agents) > 0 {
		h.broadcastAgents()
	}
}
