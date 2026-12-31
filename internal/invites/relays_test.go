package invites

import (
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/iroh"
)

func (h *host) pathOf(id string) string {
	h.t.Helper()
	list, err := h.inv.List("")
	if err != nil {
		h.t.Fatal(err)
	}
	for _, i := range list {
		if i.ID == id {
			return i.Path
		}
	}
	h.t.Fatalf("link %s is not listed", id)
	return ""
}

// Showing the list is enough to learn whether a peer answers, and a change is
// announced so that the view follows.
func TestListFindsOutWhetherPeersAnswer(t *testing.T) {
	a, b, _, _, onA, _ := linked(t, Scope{})
	eventually(t, "a path to B", func() bool { a.clock.Advance(probeEvery); return a.pathOf(onA.ID) == iroh.PathDirect })

	b.tr.set(true)
	a.tr.SetRelays(false, nil) // drops the connection
	a.inv.Wake()
	seen := a.changes.Load()
	eventually(t, "B to be unreachable", func() bool { a.clock.Advance(probeEvery); return a.pathOf(onA.ID) == PathUnreachable })
	if a.changes.Load() == seen {
		t.Error("nothing announced that B went away")
	}

	// B is back: once its cool-down is over the next look finds it.
	b.tr.set(false)
	a.clock.Advance(unreachableFor + time.Second)
	eventually(t, "B to answer again", func() bool { return a.pathOf(onA.ID) == iroh.PathDirect })

	if _, err := a.inv.Revoke(onA.ID); err != nil {
		t.Fatal(err)
	}
	if got := a.pathOf(onA.ID); got != "" {
		t.Errorf("path of a revoked link = %q", got)
	}
}

func TestSetRelays(t *testing.T) {
	a, _, _, _, _, _ := linked(t, Scope{})
	if _, err := a.inv.SetRelays(config.RelayConfig{Custom: []string{"relay.example"}}); err == nil {
		t.Fatal("accepted a relay that is no URL")
	}
	if up, _ := a.tr.state(); !up {
		t.Fatal("refused settings took the endpoint down")
	}
	got, err := a.inv.SetRelays(config.RelayConfig{Custom: []string{" https://mine.example/ "}})
	if err != nil || len(got.Custom) != 1 || got.Custom[0] != "https://mine.example/" || got.Public || got.EndpointID != "epa" {
		t.Fatalf("relays = %+v, %v", got, err)
	}
	eventually(t, "the endpoint to come back", func() bool { return a.inv.Relays().Running })
}
