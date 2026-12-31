package store

import (
	"path/filepath"
	"testing"
)

func TestRevokeAgentMsgHostSparesOtherHostsAndGrants(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []struct{ id, host, grant string }{{"gone", "old", ""}, {"granted", "old", "g1"}, {"other", "new", ""}} {
		_, err := s.UpsertAgentMsgLink(AgentMsgLink{ID: r.id, FromHost: r.host, FromAgent: r.id, ToSession: "mine", Delivery: "steer"})
		must(err)
		_, err = s.AddAgentMsgLinkRequest(AgentMsgLinkRequest{ID: r.id, Role: "target", Session: "mine", PeerHost: r.host, PeerAgent: r.id})
		must(err)
		must(s.AddAgentMsgRequest(AgentMsgRequest{RequestID: r.id, Session: "mine", ToHost: r.host, ToAgent: "a", Status: "open", GrantID: r.grant}))
		must(s.AddAgentMsgObligation(AgentMsgObligation{RequestID: r.id, Session: "mine", AskerHost: r.host, AskerAgent: "a", Status: "pending", GrantID: r.grant}))
		must(s.AddAgentMsgOutbox(AgentMsgOutbox{ID: r.id, ToHost: r.host, ToAgent: "a", Kind: "send", Envelope: "{}", Status: "pending", GrantID: r.grant}))
	}
	targets, err := s.RevokeAgentMsgHost("old", 9)
	must(err)
	if _, ok := targets["mine"]; !ok || len(targets) != 1 {
		t.Errorf("targets = %v", targets)
	}
	links, err := s.AllAgentMsgLinks()
	must(err)
	asks, err := s.AgentMsgLinkRequests("target")
	must(err)
	if len(links) != 1 || links[0].FromHost != "new" || len(asks) != 1 || asks[0].PeerHost != "new" {
		t.Errorf("links %+v, requests %+v", links, asks)
	}
	for id, want := range map[string][3]string{"gone": {"gone", "closed", "failed"}, "granted": {"open", "pending", "pending"}, "other": {"open", "pending", "pending"}} {
		req, err := s.AgentMsgRequest(id)
		must(err)
		ob, err := s.AgentMsgObligation(id)
		must(err)
		out, err := s.AgentMsgOutbox(id)
		must(err)
		if got := [3]string{req.Status, ob.Status, out.Status}; got != want {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
}
