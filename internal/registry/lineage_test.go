package registry

import (
	"context"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/lineage"
)

func TestSessionOriginIsRecordedAtStart(t *testing.T) {
	r, db, _ := phaseSetup(t, &phaseFactory{}, config.Launch{Cmd: "fake"})
	cwd := t.TempDir()
	seedForkSource(t, db, cwd)
	origin := func(id string) lineage.Source {
		t.Helper()
		got, err := db.SessionLineage(id, 1)
		if err != nil || got.Origin == nil {
			t.Fatalf("lineage of %s = %+v, %v", id, got, err)
		}
		return got.Origin.Source
	}
	asked := lineage.Source{Kind: lineage.Message, Agent: "paddler:ops", Session: "ops-1", ThreadID: "thr_1", MessageID: "msg_1"}
	ctx := lineage.With(context.Background(), asked)

	spec := existing(cwd)
	s, err := r.Spawn(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := origin(s.ID); got != asked {
		t.Fatalf("spawn origin = %+v", got)
	}
	if s, err = r.Spawn(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if got := origin(s.ID); got != (lineage.Source{Kind: lineage.Tandem}) {
		t.Fatalf("unattributed spawn origin = %+v", got)
	}
	spec.HandoffFrom = "src"
	if s, err = r.Spawn(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if got := origin(s.ID); got != (lineage.Source{Kind: lineage.Handoff, Session: "src"}) {
		t.Fatalf("hand-off origin = %+v", got)
	}
	if s, err = r.Fork(ctx, ForkRequest{SourceID: "src"}); err != nil {
		t.Fatal(err)
	}
	if got := origin(s.ID); got != (lineage.Source{Kind: lineage.Fork, Session: "src"}) {
		t.Fatalf("fork origin = %+v", got)
	}
}
