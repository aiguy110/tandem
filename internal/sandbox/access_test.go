package sandbox

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
)

func testAccess(t *testing.T, file string, answer bool) (*Access, *[]AccessRequest) {
	t.Helper()
	asked := &[]AccessRequest{}
	a, err := OpenAccess(file, &Access{SessionID: "s", Sandbox: "b",
		Groups: map[string]config.SandboxAccessGroup{
			"acme":   {Label: "Acme", Targets: map[string]string{"acme-main": "100.64.0.1:22"}},
			"globex": {Label: "Globex", Targets: map[string]string{"globex-main": "100.64.0.2:22"}},
		},
		Ask:  func(_ context.Context, r AccessRequest) (bool, error) { *asked = append(*asked, r); return answer, nil },
		Dial: func(ctx context.Context, address string) (net.Conn, error) { return echo(ctx, address) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, asked
}

func TestAccessLocksSessionToOneGroup(t *testing.T) {
	ctx, file := context.Background(), filepath.Join(t.TempDir(), "grant.json")
	a, asked := testAccess(t, file, true)
	if _, err := a.Connect(ctx, "acme-main"); err == nil {
		t.Fatal("connected before any grant")
	}
	if _, err := a.Request(ctx, "acme", "ticket 1"); err != nil {
		t.Fatal(err)
	}
	conn, err := a.Connect(ctx, "acme-main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Connect(ctx, "globex-main"); err == nil {
		t.Fatal("reached a target of another group")
	}
	if _, err := a.Request(ctx, "globex", "also this"); err == nil || !strings.Contains(err.Error(), "new session") {
		t.Fatalf("second group: %v", err)
	}
	if len(*asked) != 1 {
		t.Fatalf("the user was asked %d times", len(*asked))
	}
	a.Close()
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection outlived the session")
	}

	// The lock survives a daemon restart.
	again, asked := testAccess(t, file, true)
	if _, err := again.Request(ctx, "globex", "after restart"); err == nil || len(*asked) != 0 {
		t.Fatalf("restart lifted the lock: %v, asked %d", err, len(*asked))
	}
	if _, err := again.Connect(ctx, "acme-main"); err != nil {
		t.Fatalf("restart lost the grant: %v", err)
	}
}

func TestDeniedAccessGrantsNothing(t *testing.T) {
	ctx := context.Background()
	a, _ := testAccess(t, filepath.Join(t.TempDir(), "grant.json"), false)
	if _, err := a.Request(ctx, "acme", "please"); err == nil {
		t.Fatal("denied request succeeded")
	}
	if _, err := a.Connect(ctx, "acme-main"); err == nil {
		t.Fatal("connected after a denial")
	}
}
