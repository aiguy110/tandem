package iroh

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// newTestTransport runs the real helper without any relay.
func newTestTransport(t *testing.T, seed byte) *Transport {
	t.Helper()
	tr := New(Config{SecretKey: bytes.Repeat([]byte{seed}, 32), ALPNs: []string{"test/1"}})
	t.Cleanup(tr.Stop)
	return tr
}

// An old connection that lingers must not hide the one in use, and its end must
// not hide it either.
func TestPathFollowsTheNewestConnection(t *testing.T) {
	calls := 0
	tr := New(Config{SecretKey: bytes.Repeat([]byte{3}, 32), OnPath: func(string) { calls++ }})
	step := func(conn uint64, kind, want string, wantCalls int) {
		t.Helper()
		tr.setPath("p", conn, kind)
		if got := tr.Path("p"); got != want || calls != wantCalls {
			t.Fatalf("path = %q after %d changes, want %q after %d", got, calls, want, wantCalls)
		}
	}
	step(1, PathRelayed, PathRelayed, 1)
	step(2, PathDirect, PathDirect, 2)
	step(1, PathDirect, PathDirect, 2)
	step(1, "", PathDirect, 2)
	step(1, "", PathDirect, 2)
	step(2, "", "", 3)
}

func TestTransportStreamsAndRestart(t *testing.T) {
	if !Available() {
		t.Skip("the Iroh helper is not staged (scripts/stage-iroh-helper.sh)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a, b := newTestTransport(t, 1), newTestTransport(t, 2)
	addrB, err := b.Online(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if addrB.ID != b.ID() || len(addrB.Relays) != 0 || len(addrB.Direct) == 0 {
		t.Fatalf("address = %+v, want ID %s without relays", addrB, b.ID())
	}
	echo := func(from, to *Transport, addr Address, msg string) {
		t.Helper()
		got := make(chan error, 1)
		go func() {
			s, err := to.Accept(ctx)
			if err == nil {
				if s.Peer != from.ID() || s.ALPN != "test/1" {
					t.Errorf("stream from %s over %s, want %s", s.Peer, s.ALPN, from.ID())
				}
				_, err = io.Copy(s, s)
				s.Close()
			}
			got <- err
		}()
		c, err := from.Dial(ctx, addr, "test/1")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := io.WriteString(c, msg); err != nil {
			t.Fatal(err)
		}
		c.(*net.UnixConn).CloseWrite()
		if back, err := io.ReadAll(c); err != nil || string(back) != msg {
			t.Fatalf("echo = %q, %v", back, err)
		}
		if err := <-got; err != nil {
			t.Fatal(err)
		}
	}
	echo(a, b, addrB, "hello")
	for a.Path(b.ID()) != PathDirect || b.Path(a.ID()) != PathDirect {
		if ctx.Err() != nil {
			t.Fatalf("paths = %q, %q", a.Path(b.ID()), b.Path(a.ID()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// b answers over the connection a made, without knowing where a is.
	echo(b, a, Address{ID: a.ID()}, "and back")

	// A crashed helper comes back, and peers can dial again.
	b.mu.Lock()
	h := b.helper
	b.mu.Unlock()
	h.cmd.Process.Kill()
	<-h.done
	for {
		b.mu.Lock()
		up := b.helper != nil && b.helper != h
		b.mu.Unlock()
		if up {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("the helper did not restart")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if addrB, err = b.Online(ctx); err != nil {
		t.Fatal(err)
	}
	echo(b, a, a.Address(), "after a crash")

	// New relays need a new start, and nothing of the old one is left over.
	b.SetRelays(false, nil)
	if s := b.Status(); s.Running || s.Err != nil || b.Path(a.ID()) != "" || b.Address().ID != "" {
		t.Fatalf("after SetRelays: %+v, path %q, address %+v", s, b.Path(a.ID()), b.Address())
	}
	if addrB, err = b.Online(ctx); err != nil || !b.Status().Running {
		t.Fatalf("restart: %v, %+v", err, b.Status())
	}
	echo(b, a, a.Address(), "after new relays")

	b.Stop()
	short, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if _, err := a.Dial(short, addrB, "test/1"); err == nil {
		t.Fatal("dialled a stopped endpoint")
	}
}
