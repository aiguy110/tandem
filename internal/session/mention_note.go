package session

import (
	"log/slog"
	"regexp"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
)

// agentMentionPrefix matches the reference kinds that name messaging endpoints.
const agentMentionPrefix = `@(?i:session|paddler):`

var sessionMentionPattern = regexp.MustCompile(agentMentionPrefix + `\S`)

// sessionMentionRefPattern extracts complete references using the reference
// token grammar. The messaging resolver validates the endpoint itself.
var sessionMentionRefPattern = regexp.MustCompile(agentMentionPrefix + `[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*`)

// sessionMentionNote is appended, for the agent only, to a user prompt that
// mentions another Tandem agent. Harnesses such as Claude Code ship their own
// messaging/subagent tools and otherwise tend to reach for those, which cannot
// reach a Tandem agent.
const sessionMentionNote = "[Tandem note — not shown to the user: `@session:<host>/<agent>` names a Tandem-managed session; " +
	"`@paddler:<host>/<slug>` names a Tandem paddler, reached through its current primary session. " +
	"To contact either, use the `tandem-messages` MCP tools (`messages_directory`, `messages_send`), not any messaging, team, or subagent " +
	"tools built into your harness — those cannot reach Tandem agents. Mentioning an agent links it to you " +
	"automatically (Tandem tells you if that fails), so message it directly with `messages_send`; use `messages_request_link` only if a send " +
	"reports that no link exists.]"

// SessionMentionRefs returns distinct @session: and @paddler: references in
// first-appearance order. A trailing sentence period is not part of a reference.
func SessionMentionRefs(text string) []string {
	var refs []string
	seen := map[string]bool{}
	for _, m := range sessionMentionRefPattern.FindAllString(text, -1) {
		m = strings.TrimRight(m, ".")
		if strings.HasSuffix(m, "/") {
			continue
		}
		key := strings.ToLower(m)
		if seen[key] {
			continue
		}
		seen[key] = true
		refs = append(refs, m)
	}
	return refs
}

// RewriteMentionRefs replaces whole agent references in text by renamed, keyed
// as SessionMentionRefs returned them (matched case-insensitively).
func RewriteMentionRefs(text string, renamed map[string]string) string {
	return sessionMentionRefPattern.ReplaceAllStringFunc(text, func(m string) string {
		ref := strings.TrimRight(m, ".")
		for from, to := range renamed {
			if strings.EqualFold(from, ref) {
				return to + m[len(ref):]
			}
		}
		return m
	})
}

// WithSessionMentionNote returns blocks with sessionMentionNote appended when any
// text block mentions an agent, and tells OnSessionMention listeners which
// agents the user mentioned. The transcript keeps the user's original blocks;
// only what the adapter receives changes.
func (s *Session) WithSessionMentionNote(blocks []agentadapter.PromptBlock) []agentadapter.PromptBlock {
	mentioned := false
	var refs []string
	seen := map[string]bool{}
	for _, block := range blocks {
		if block.Type != "text" || !sessionMentionPattern.MatchString(block.Text) {
			continue
		}
		mentioned = true
		for _, ref := range SessionMentionRefs(block.Text) {
			if key := strings.ToLower(ref); !seen[key] {
				seen[key] = true
				refs = append(refs, ref)
			}
		}
	}
	if !mentioned {
		return blocks
	}
	slog.Debug("appending agent-mention messaging note to prompt", "session_id", s.ID, "refs", len(refs))
	if len(refs) > 0 {
		s.notifySessionMention(refs)
	}
	note := sessionMentionNote
	s.mu.Lock()
	for _, ref := range refs {
		key := strings.ToLower(ref)
		if detail, ok := s.spawnedMentions[key]; ok {
			note += "\n" + detail
			delete(s.spawnedMentions, key)
		}
	}
	s.mu.Unlock()
	out := append([]agentadapter.PromptBlock(nil), blocks...)
	return append(out, agentadapter.PromptBlock{Type: "text", Text: "\n\n" + note})
}

// NoteSpawnedMention records that ref (an `@session:` reference) names an agent
// an `@new-repo-session:` reference in the prompt about to be enqueued just spawned
// in repo with the named profile ("" for a plain default spawn). The prompt's
// agent-only note then tells this agent the new agent has no task yet.
func (s *Session) NoteSpawnedMention(ref, repo, profile string) {
	with := "the default agent settings"
	if profile != "" {
		with = "profile " + profile
	}
	detail := "[Tandem note — not shown to the user: `" + ref + "` was just spawned for you in `" + repo + "` with " + with +
		". It has no task yet: your first `messages_send` to it is its assignment, so make that message a complete, self-contained brief.]"
	s.noteSpawned(ref, detail)
}

func (s *Session) noteSpawned(ref, detail string) {
	s.mu.Lock()
	if s.spawnedMentions == nil {
		s.spawnedMentions = map[string]string{}
	}
	s.spawnedMentions[strings.ToLower(ref)] = detail
	s.mu.Unlock()
}

// NoteSpawnedPaddlerMention is NoteSpawnedMention for a fresh session of
// standing paddler slug, which starts with its charter and memory.
func (s *Session) NoteSpawnedPaddlerMention(ref, slug string) {
	detail := "[Tandem note — not shown to the user: `" + ref + "` was just started for you as a fresh session of the standing paddler `" + slug +
		"`, with its charter and memory but no task yet: your first `messages_send` to it is its assignment, so make that message a complete, self-contained brief.]"
	s.noteSpawned(ref, detail)
}

// OnSessionMention registers cb to be called with the agent references a user
// prompt to this session mentions (relayed agent messages are not included).
// cb runs on its own goroutine. The returned func unregisters it.
func (s *Session) OnSessionMention(cb func(refs []string)) func() {
	s.mu.Lock()
	if s.mentionListeners == nil {
		s.mentionListeners = map[uint64]func([]string){}
	}
	id := s.nextListener
	s.nextListener++
	s.mentionListeners[id] = cb
	s.mu.Unlock()
	return func() { s.mu.Lock(); delete(s.mentionListeners, id); s.mu.Unlock() }
}

func (s *Session) notifySessionMention(refs []string) {
	s.mu.RLock()
	callbacks := make([]func([]string), 0, len(s.mentionListeners))
	for _, cb := range s.mentionListeners {
		callbacks = append(callbacks, cb)
	}
	s.mu.RUnlock()
	for _, cb := range callbacks {
		go cb(append([]string(nil), refs...))
	}
}
