package registry

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/wire"
)

// Imported subagent transcripts (docs/subagents.md, "History"). An importer
// links a subagent's transcript to the session that spawned it through
// HistorySession.ParentExternalID. Such a child is never a resume target of
// its own; resuming its root session brings the indexed tree back as idle,
// read-only subagent sessions with the transcripts replayed from the index.

// historyRoot follows item's parent links to the top-level indexed session
// of its subagent tree. It reports false when an ancestor is not indexed.
func historyRoot(item store.HistorySession, indexed []store.HistorySession) (store.HistorySession, bool) {
	byID := make(map[string]store.HistorySession, len(indexed))
	for _, candidate := range indexed {
		if candidate.Source == item.Source && candidate.Agent == item.Agent {
			byID[candidate.ExternalID] = candidate
		}
	}
	for range len(byID) + 1 {
		if item.ParentExternalID == "" {
			return item, true
		}
		parent, ok := byID[item.ParentExternalID]
		if !ok {
			return store.HistorySession{}, false
		}
		item = parent
	}
	return store.HistorySession{}, false
}

// materializeHistorySubagents hosts the indexed subagent transcripts below
// root, the imported session just resumed as parentID, as idle read-only
// subagent sessions, parents before their children. A child's external ID is
// its history ID, which importers set to the agent's live child-session ID
// (omp: `<root id>/<agentId>`), so a later live announce of the same child
// reuses its session. Nothing happens when parentID already has subagents.
func (r *Registry) materializeHistorySubagents(parentID string, root store.HistorySession, indexed []store.HistorySession) {
	if len(r.subagentChildren(parentID)) > 0 {
		return
	}
	children := map[string][]store.HistorySession{}
	for _, item := range indexed {
		if item.Source == root.Source && item.Agent == root.Agent && item.ParentExternalID != "" {
			children[item.ParentExternalID] = append(children[item.ParentExternalID], item)
		}
	}
	if len(children[root.ExternalID]) == 0 {
		return
	}
	for _, siblings := range children {
		slices.SortFunc(siblings, func(a, b store.HistorySession) int {
			return cmp.Or(cmp.Compare(historyCreated(a), historyCreated(b)), strings.Compare(a.ExternalID, b.ExternalID))
		})
	}
	type pending struct {
		parentID string
		item     store.HistorySession
	}
	var queue []pending
	for _, item := range children[root.ExternalID] {
		queue = append(queue, pending{parentID, item})
	}
	hosted := 0
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		id, err := r.materializeHistorySubagent(next.parentID, next.item)
		if err != nil {
			// Its own subagents have nowhere to attach either.
			slog.Warn("materialise history subagent failed", "parent_session_id", next.parentID, "agent", next.item.Agent, "external_id", next.item.ExternalID, "error", err)
			continue
		}
		hosted++
		for _, item := range children[next.item.ExternalID] {
			queue = append(queue, pending{id, item})
		}
	}
	slog.Info("materialised history subagent sessions", "session_id", parentID, "agent", root.Agent, "external_id", root.ExternalID, "count", hosted)
}

func historyCreated(item store.HistorySession) int64 {
	if item.CreatedAt != nil {
		return *item.CreatedAt
	}
	return 0
}

// materializeHistorySubagent hosts one indexed child under parentID and
// replays its transcript, returning the new session's id.
func (r *Registry) materializeHistorySubagent(parentID string, item store.HistorySession) (string, error) {
	r.subMu.RLock()
	existing := r.subIndex.ids[item.ExternalID]
	r.subMu.RUnlock()
	if existing != "" {
		// Replaying into it would duplicate the transcript it already holds.
		return "", fmt.Errorf("subagent already hosted as session %s", existing)
	}
	entries, err := r.store.HistoryEntries(item.Source, item.Agent, item.ExternalID)
	if err != nil {
		return "", err
	}
	var meta struct {
		Description string `json:"description"`
	}
	_ = json.Unmarshal(item.SourceMeta, &meta)
	title := item.Title
	if err := r.applySubagentUpdate(parentID, agentadapter.SubagentUpdate{ExternalID: item.ExternalID, Title: &title, Description: &meta.Description}, nil); err != nil {
		return "", err
	}
	r.subMu.RLock()
	id := r.subIndex.ids[item.ExternalID]
	child := r.subagents[id]
	r.subMu.RUnlock()
	if child == nil {
		return "", fmt.Errorf("subagent session %s closed while materialising", id)
	}
	events := historyTranscriptEvents(entries)
	for _, ev := range events {
		if !child.adapter.deliver(ev) {
			return "", fmt.Errorf("subagent session %s closed while replaying its transcript", id)
		}
	}
	slog.Info("materialised history subagent session", "session_id", id, "parent_session_id", parentID, "agent", item.Agent, "external_id", item.ExternalID, "entries", len(entries), "events", len(events))
	return id, nil
}

// historyTranscriptEvents renders indexed history entries as transcript
// events: user text as user messages, assistant text as agent messages, and
// tool output as completed tool calls. The index keeps text only, so other
// records (tool calls, instructions, summaries, metadata) are left out. An
// entry its importer left unclassified is classified by its vendor role.
func historyTranscriptEvents(entries []store.HistoryEntry) []eventlog.Event {
	out := make([]eventlog.Event, 0, len(entries))
	previous := ""
	for i, entry := range entries {
		class := entry.Class
		if class == "" {
			switch role := strings.ToLower(entry.Role); {
			case role == "user", role == "assistant":
				class = role
			case strings.Contains(role, "tool"):
				class = "tool_result"
			}
		}
		var payload wire.Event
		switch class {
		case "user":
			payload = agentadapter.UserMessageEvent{Text: entry.Text, Blocks: []agentadapter.PromptBlock{{Type: "text", Text: entry.Text}}}
		case "assistant":
			text := entry.Text
			// Consecutive agent chunks join into one message; keep the
			// original messages apart.
			if previous == "message_chunk" {
				text = "\n\n" + text
			}
			payload = agentadapter.MessageChunkEvent{Text: text}
		case "tool_result":
			payload = agentadapter.ToolCallEvent{
				ID: "history-" + entry.ExternalID, Title: "Tool output", Status: agentadapter.ToolDone,
				ToolCallDetails: agentadapter.ToolCallDetails{Content: []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": entry.Text}}}},
			}
		default:
			continue
		}
		event, err := eventlog.Encode(payload)
		if err != nil {
			slog.Error("history entry not replayed", "entry", i, "class", class, "error", err)
			continue
		}
		out = append(out, event)
		previous = event.Kind
	}
	return out
}
