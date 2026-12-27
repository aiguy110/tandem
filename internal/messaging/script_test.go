package messaging

import (
	"context"
	"strings"
	"testing"
)

// An automation script calls messaging with its run ID. It lists the
// directory and sends as the paddler it acts for, over that paddler's links,
// and may address paddlers only.
func TestScriptRunMessagesPaddlersAsItsPaddler(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, "local", hostOpts{})
	setupPaddler(h)
	h.addSession("other", "Other")
	h.svc.opts.ScriptRun = func(id string) (string, bool) {
		switch id {
		case "run-roster":
			return "roster", true
		case "run-plain":
			return "", true
		}
		return "", false
	}

	for _, run := range []string{"run-roster", "run-plain"} {
		entries, err := h.svc.Directory(ctx, run, "")
		if err != nil {
			t.Fatalf("%s directory: %v", run, err)
		}
		refs := map[string]bool{}
		for _, e := range entries {
			refs[e.Ref] = e.CanMessage
		}
		if can, ok := refs[paddlerTestRef]; !ok || can {
			t.Fatalf("%s directory = %v, want %s listed without a link", run, refs, paddlerTestRef)
		}
	}

	// The paddler's script sees which threads the paddler's sessions hold;
	// anyone else does not.
	if err := h.db.SetPaddlerThread("roster", "script:/repo:dispatch.ts:2.3", "other"); err != nil {
		t.Fatal(err)
	}
	for run, want := range map[string]int{"run-roster": 1, "run-plain": 0} {
		entries, err := h.svc.Directory(ctx, run, "Other")
		if err != nil || len(entries) != 1 || len(entries[0].Threads) != want {
			t.Fatalf("%s directory = %+v err = %v, want %d thread(s)", run, entries, err, want)
		}
	}

	if _, err := h.svc.SendMessage(ctx, "run-roster", paddlerTestRef, "routes changed", "", false, false, 0); rejectionCode(err) != ErrNoLink {
		t.Fatalf("unlinked script send = %v, want %s", err, ErrNoLink)
	}
	roster := Address{Host: "local", Agent: PaddlerEndpointID("roster"), Name: "roster"}
	if err := h.svc.SetLink(paddlerTestID, LinkInput{From: roster}); err != nil {
		t.Fatal(err)
	}
	entries, err := h.svc.Directory(ctx, "run-roster", "coordinates releases")
	if err != nil || len(entries) != 1 || !entries[0].CanMessage {
		t.Fatalf("linked directory = %+v, err = %v", entries, err)
	}
	res, err := h.svc.SendMessage(ctx, "run-roster", paddlerTestRef, "routes changed", "", false, false, 0)
	if err != nil || res.Ref != paddlerTestRef || res.Status != StatusQueued || res.ThreadID == "" {
		t.Fatalf("linked script send = %+v, err = %v", res, err)
	}

	rejected := []struct {
		name, run, to string
		expectsReply  bool
		want          string
	}{
		{"session target", "run-roster", "@session:local/other", false, "paddlers only"},
		{"own paddler", "run-roster", "@paddler:local/roster", false, "own paddler"},
		{"ask", "run-roster", paddlerTestRef, true, "plain messages"},
		{"no paddler", "run-plain", paddlerTestRef, false, "wakes none"},
	}
	for _, c := range rejected {
		_, err := h.svc.SendMessage(ctx, c.run, c.to, "hi", "", c.expectsReply, false, 0)
		if rejectionCode(err) != ErrInvalid || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: send = %v, want invalid mentioning %q", c.name, err, c.want)
		}
	}
	if _, err := h.svc.RequestLink(ctx, "run-roster", paddlerTestRef, "why"); err == nil || !strings.Contains(err.Error(), "may only call") {
		t.Fatalf("script request_link = %v, want a scripts-may-only error", err)
	}
	if _, err := h.svc.Directory(ctx, "run-gone", ""); err == nil || !strings.Contains(err.Error(), "unknown calling agent") {
		t.Fatalf("finished run directory = %v, want unknown caller", err)
	}
}
