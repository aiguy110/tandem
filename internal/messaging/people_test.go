package messaging

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/federation"
)

// personChannel adds handle (granted the test paddler) and a channel acting
// for them, and returns the channel's token.
func personChannel(t *testing.T, h *testHost, handle string) string {
	t.Helper()
	if handle != OwnerHandle {
		if code, out := channelCall(t, h, "tok", http.MethodPost, PeopleAdminPath, map[string]any{"handle": handle, "paddlers": []string{paddlerTestSlug}}); code != http.StatusOK {
			t.Fatalf("add %s: %d %v", handle, code, out)
		}
	}
	code, created := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": handle + "-tg", "user": handle, "allowedTo": []string{paddlerTestSlug}})
	token, _ := created["token"].(string)
	if code != http.StatusOK || token == "" {
		t.Fatalf("create channel for %s: %d %v", handle, code, created)
	}
	return token
}

// A person reaches only the paddlers they are granted, is framed as someone
// the user trusts, and loses access when the grant is revoked.
func TestPersonGrantsAndFraming(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	ids := setupPaddler(h)
	primary, adapter := h.addSession("primary", "Primary")
	ids.primary(primary)
	startMessageInbox(h)

	if code, out := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": "early", "user": "tien", "allowedTo": []string{paddlerTestSlug}}); code != http.StatusBadRequest {
		t.Fatalf("channel for an unknown person: %d %v", code, out)
	}
	if code, out := channelCall(t, h, "tok", http.MethodPost, PeopleAdminPath, map[string]any{"handle": "tien", "name": "Tien"}); code != http.StatusOK {
		t.Fatalf("add tien: %d %v", code, out)
	}
	if code, out := channelCall(t, h, "tok", http.MethodPost, ChannelAdminPath, map[string]any{"name": "early", "user": "tien", "allowedTo": []string{paddlerTestSlug}}); code != http.StatusBadRequest || !strings.HasPrefix(out["error"].(string), ErrAccessDenied) {
		t.Fatalf("channel to an ungranted paddler: %d %v", code, out)
	}
	token := personChannel(t, h, "tien")
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"send", map[string]any{"body": "can you book the dentist?"}); code != http.StatusOK {
		t.Fatalf("send: %d %v", code, out)
	}
	eventually(t, "the paddler to hear from tien", func() bool { return len(adapter.promptTexts()) == 1 })
	prompt := adapter.promptTexts()[0]
	for _, want := range []string{`from="@user:hostA/tien"`, "a person your user has given access to you", "within your normal permissions"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "untrusted") {
		t.Fatalf("a granted person is framed as untrusted:\n%s", prompt)
	}
	// The answer comes from the paddler, but records the session that wrote it.
	if _, err := h.svc.Send(context.Background(), primary.ID, "@user:hostA/tien", "booked", ""); err != nil {
		t.Fatal(err)
	}
	msgs, err := h.svc.UserMessages(context.Background(), "tien", 0, "", 0, 0)
	if err != nil || len(msgs) != 2 || msgs[0].SessionID != "" || msgs[1].SessionID != primary.ID || msgs[1].PeerEndpoint != paddlerTestID {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	adapter.release()

	if code, out := channelCall(t, h, "tok", http.MethodDelete, PeopleAdminPath+"?handle=tien&paddler="+paddlerTestSlug, nil); code != http.StatusOK {
		t.Fatalf("revoke: %d %v", code, out)
	}
	if code, out := channelCall(t, h, token, http.MethodPost, ChannelPath+"send", map[string]any{"body": "again"}); code != http.StatusBadRequest || !strings.HasPrefix(out["error"].(string), ErrAccessDenied) {
		t.Fatalf("send after revoke: %d %v", code, out)
	}
	if code, _ := channelCall(t, h, "tok", http.MethodDelete, PeopleAdminPath+"?handle=tien", nil); code != http.StatusOK {
		t.Fatalf("remove: %d", code)
	}
	if code, _ := channelCall(t, h, token, http.MethodGet, ChannelPath+"me", nil); code != http.StatusUnauthorized {
		t.Fatalf("channel of a removed person still works: %d", code)
	}
}

// The browser's people actions add, grant, revoke and remove, and refuse
// handles that would silently change or re-create someone.
func TestPeopleAdmin(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	setupPaddler(h)
	reach := func(handle string) bool {
		t.Helper()
		ok, err := h.svc.st.PersonMayReach(handle, paddlerTestSlug)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, step := range []struct {
		name  string
		req   PeopleAdminRequest
		err   string
		want  int
		reach bool
	}{
		{"grant unknown person", PeopleAdminRequest{Action: "grant", Person: "tien", Slug: paddlerTestSlug}, "no person", 0, false},
		{"add owner", PeopleAdminRequest{Action: "add", Person: OwnerHandle, Slug: paddlerTestSlug}, "is not owner", 0, false},
		{"add invalid handle", PeopleAdminRequest{Action: "add", Person: "my wife", Slug: paddlerTestSlug}, "handle uses letters", 0, false},
		{"add to unknown paddler", PeopleAdminRequest{Action: "add", Person: "tien", Slug: "nobody"}, "no paddler", 0, false},
		{"add", PeopleAdminRequest{Action: "add", Person: "tien", Name: "Tien", Slug: paddlerTestSlug}, "", 1, true},
		{"add again", PeopleAdminRequest{Action: "add", Person: "tien", Name: "Other", Slug: paddlerTestSlug}, "already exists", 1, true},
		{"revoke", PeopleAdminRequest{Action: "revoke", Person: "tien", Slug: paddlerTestSlug}, "", 1, false},
		{"grant", PeopleAdminRequest{Action: "grant", Person: "tien", Slug: paddlerTestSlug}, "", 1, true},
		{"unknown action", PeopleAdminRequest{Action: "promote", Person: "tien"}, "unknown people action", 1, true},
		{"remove", PeopleAdminRequest{Action: "remove", Person: "tien"}, "", 0, false},
		{"remove again", PeopleAdminRequest{Action: "remove", Person: "tien"}, "no person", 0, false},
	} {
		people, err := h.svc.PeopleAdmin(step.req)
		if step.err == "" && err != nil || step.err != "" && (err == nil || !strings.Contains(err.Error(), step.err)) {
			t.Fatalf("%s: err = %v, want %q", step.name, err, step.err)
		}
		if err != nil {
			if people, err = h.svc.People(); err != nil {
				t.Fatal(err)
			}
		}
		if len(people) != step.want || reach("tien") != step.reach || len(people) == 1 && people[0].Name != "Tien" {
			t.Fatalf("%s: people = %+v, reach = %v", step.name, people, reach("tien"))
		}
	}
}

// A paddler that heard from a person acts for them: its messages to another
// host carry the person, and that host rejects them until it accepts the
// person. Another host's owner is accepted once that host may operate here.
func TestPeopleTagsCrossHosts(t *testing.T) {
	for _, tc := range []struct {
		handle string
		allow  func(net *testNet, b *testHost)
	}{
		{"tien", func(_ *testNet, b *testHost) { b.svc.opts.AcceptPeople = []string{"host?/tien"} }},
		{OwnerHandle, func(net *testNet, _ *testHost) { net.setLevel("hostA", "hostB", federation.LevelOperate) }},
	} {
		t.Run(tc.handle, func(t *testing.T) {
			net := newNet()
			a := newTestHost(t, "hostA", hostOpts{net: net})
			b := newTestHost(t, "hostB", hostOpts{net: net})
			ids := setupPaddler(a)
			primary, adapter := a.addSession("primary", "Primary")
			ids.primary(primary)
			startMessageInbox(a)
			_, carol := b.addSession("carol", "carol")
			b.link(Address{Host: "hostA", Agent: paddlerTestID}, "carol")
			ctx := context.Background()

			// Before anyone speaks through a channel the paddler acts for no one.
			if _, err := a.svc.Send(ctx, primary.ID, "@session:hostB/carol", "plain", ""); err != nil {
				t.Fatalf("untagged send: %v", err)
			}
			token := personChannel(t, a, tc.handle)
			code, sent := channelCall(t, a, token, http.MethodPost, ChannelPath+"send", map[string]any{"body": "ask carol"})
			if code != http.StatusOK {
				t.Fatalf("channel send: %d %v", code, sent)
			}
			eventually(t, "the paddler to hear the request", func() bool { return len(adapter.promptTexts()) == 1 })
			tag := "hostA/" + tc.handle
			// Acting for the person sticks to the session, even on a new thread.
			if _, err := a.svc.Send(ctx, primary.ID, "@session:hostB/carol", "for them", ""); rejectionCode(err) != ErrAccessDenied || !strings.Contains(err.Error(), tag) {
				t.Fatalf("send acting for %s to a host that does not accept them: %v", tag, err)
			}
			tc.allow(net, b)
			if _, err := a.svc.Send(ctx, primary.ID, "@session:hostB/carol", "for them", sent["threadId"].(string)); err != nil {
				t.Fatalf("send once hostB accepts %s: %v", tag, err)
			}
			eventually(t, "carol to get the tagged message", func() bool {
				texts := append(carol.promptTexts(), carol.steerTexts()...)
				return len(texts) == 2 && strings.Contains(texts[1], "The sender acts for "+tag+".")
			})
			adapter.release()
		})
	}
}
