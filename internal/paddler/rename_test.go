package paddler

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

func TestRenamePaddlerKeepsHomeAndFormerReferences(t *testing.T) {
	svc, sessions := testService(t)
	createRelease(t, svc, persistent, "durable\n")
	started := make(chan string, 1)
	adapter := newAdapter()
	gate := make(chan struct{})
	adapter.prompt = func(ctx context.Context, text string) (string, error) {
		started <- text
		select {
		case <-gate:
			return "end_turn", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	sessions.adapter = func() *testAdapter { return adapter }
	old, err := svc.SessionFor(t.Context(), "release", "")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := old.PromptWithEventWhenIdle(t.Context(), []agentadapter.PromptBlock{{Type: "text", Text: "work"}}, eventlog.Event{})
		done <- err
	}()
	take(t, started)
	if err := svc.Rename(t.Context(), "release", "delivery"); !errors.Is(err, ErrRenameBusy) {
		t.Fatalf("working rename: %v", err)
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := waitIdle(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"release", "delivery"}, {"delivery", "ship"}} {
		if err := svc.Rename(t.Context(), pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	if sessions.Get(old.ID) != nil {
		t.Fatal("old primary is still live")
	}
	files, err := svc.Files(t.Context(), "ship")
	if err != nil || files.MemoryMd != "durable\n" || !strings.Contains(files.PaddlerMd, "Ship safely.") {
		t.Fatalf("renamed files: %+v, %v", files, err)
	}
	for _, slug := range []string{"release", "delivery"} {
		row, err := svc.opts.Store.PaddlerByRef(slug)
		if err != nil || row == nil || row.Slug != "ship" {
			t.Fatalf("reference %q = %+v, %v", slug, row, err)
		}
	}
}
