package acpadapter

import (
	"context"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
)

func probeMock(t *testing.T, pages string) (bool, []ProbedSession) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required for the shared ACP mock")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return ProbeSessions(ctx, acp.Config{
		Command: node, Args: []string{mockPath(t)}, Dir: t.TempDir(),
		Env: []string{"TANDEM_MOCK_LIST_PAGES=" + pages}, Stderr: io.Discard,
	})
}

func TestProbeSessionsFollowsListPagination(t *testing.T) {
	supported, sessions := probeMock(t, "3")
	if !supported || len(sessions) != 3 {
		t.Fatalf("supported=%v sessions=%#v, want all three pages", supported, sessions)
	}
	for i, want := range []string{"sess_page_1", "sess_page_2", "sess_page_3"} {
		if sessions[i].SessionID != want {
			t.Fatalf("session %d = %q, want %q", i, sessions[i].SessionID, want)
		}
	}
}

func TestProbeSessionsCapsEndlessPagination(t *testing.T) {
	supported, sessions := probeMock(t, "endless")
	if !supported || len(sessions) != maxListPages {
		t.Fatalf("supported=%v sessions=%d, want the %d-page cap", supported, len(sessions), maxListPages)
	}
}
