package wsserver

import (
	"context"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
)

type fakeMentionLinker struct {
	Messaging
	host, agent string
	refs        []string
}

func (f *fakeMentionLinker) LinkRelayedMentions(_ context.Context, hostID, agentID string, refs []string) (map[string]string, []string) {
	f.host, f.agent, f.refs = hostID, agentID, refs
	return map[string]string{"@paddler:here/dev": "@paddler:node-1/dev"}, []string{"not linked"}
}

func TestRelayedPromptMentionsAreLinkedAndRewritten(t *testing.T) {
	f := &fakeMentionLinker{}
	h := &Handler{opts: Options{Messaging: f}}
	blocks := []agentadapter.PromptBlock{{Type: "text", Text: "Ask @paddler:Here/dev. Not @paddler:here/dev-2."}}
	m := clientMessage{T: "prompt", SessionID: "s1", Blocks: blocks}
	if got := h.linkRelayedMentions("child", &m); len(got) != 1 || got[0] != "not linked" {
		t.Fatalf("notices = %v", got)
	}
	if f.host != "child" || f.agent != "s1" || strings.Join(f.refs, " ") != "@paddler:Here/dev @paddler:here/dev-2" {
		t.Fatalf("linked %+v", f)
	}
	if got := m.Blocks[0].Text; got != "Ask @paddler:node-1/dev. Not @paddler:here/dev-2." {
		t.Fatalf("relayed text = %q", got)
	}

	m = clientMessage{T: "quick_send", Text: "see @paddler:here/dev"}
	m.Slug = "janus"
	h.linkRelayedMentions("child", &m)
	if f.agent != "paddler:janus" || m.Text != "see @paddler:node-1/dev" {
		t.Fatalf("quick send: agent %q, text %q", f.agent, m.Text)
	}
}
