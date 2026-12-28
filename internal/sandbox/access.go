package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/config"
)

// Decision is a user's answer to an access request.
type Decision struct {
	Approved bool
	// Group is the group the decision was made for.
	Group string
}

// AccessRequest is what the user is asked to approve.
type AccessRequest struct {
	SessionID string
	Sandbox   string
	Group     string
	Label     string
	Targets   []string
	// Reason is written by the agent and must be shown as untrusted.
	Reason string
}

// Access holds one session's target grant. A session gets at most one group
// for its whole life, so what it learned from one group's targets cannot be
// carried to another's. The grant is kept in a host-only file and survives
// harness and daemon restarts.
type Access struct {
	SessionID string
	Sandbox   string
	Groups    map[string]config.SandboxAccessGroup
	// Ask blocks until the user decides or ctx ends.
	Ask func(ctx context.Context, req AccessRequest) (bool, error)
	// Dial reaches a target's host:port.
	Dial Dialer

	file string

	mu      sync.Mutex
	group   string
	pending bool
	conns   map[net.Conn]struct{}
	closed  bool
}

// OpenAccess loads the session's saved grant from file, if it has one.
func OpenAccess(file string, a *Access) (*Access, error) {
	a.file, a.conns = file, map[net.Conn]struct{}{}
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read sandbox access grant: %w", err)
	}
	var saved Decision
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil, fmt.Errorf("read sandbox access grant: %w", err)
	}
	a.group = saved.Group
	return a, nil
}

// setGroups replaces the group definitions; a held group keeps its name.
func (a *Access) setGroups(groups map[string]config.SandboxAccessGroup) {
	a.mu.Lock()
	a.Groups = groups
	a.mu.Unlock()
}

// GroupInfo describes a group to the agent.
type GroupInfo struct {
	Name    string   `json:"name"`
	Label   string   `json:"label"`
	Targets []string `json:"targets"`
	Granted bool     `json:"granted"`
}

// List returns the groups the session may request and which it holds.
func (a *Access) List() []GroupInfo {
	a.mu.Lock()
	granted, groups := a.group, a.Groups
	a.mu.Unlock()
	out := make([]GroupInfo, 0, len(groups))
	for name, group := range groups {
		out = append(out, GroupInfo{Name: name, Label: group.Label, Targets: aliases(group), Granted: name == granted})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func aliases(group config.SandboxAccessGroup) []string {
	out := make([]string, 0, len(group.Targets))
	for alias := range group.Targets {
		out = append(out, alias)
	}
	sort.Strings(out)
	return out
}

// Request asks the user to grant group to the session and returns its target
// aliases once approved.
func (a *Access) Request(ctx context.Context, group, reason string) ([]string, error) {
	a.mu.Lock()
	def, ok := a.Groups[group]
	a.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown access group %q", group)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, errors.New("reason is required")
	}
	if runes := []rune(reason); len(runes) > 500 {
		reason = string(runes[:500]) + "…"
	}
	a.mu.Lock()
	switch {
	case a.closed:
		a.mu.Unlock()
		return nil, errors.New("this session is closed")
	case a.group == group:
		a.mu.Unlock()
		return aliases(def), nil
	case a.group != "":
		held := a.group
		a.mu.Unlock()
		slog.Warn("sandbox access refused: session holds another group", "session_id", a.SessionID, "sandbox", a.Sandbox, "group", group, "held", held)
		return nil, fmt.Errorf("this session is limited to %q for its lifetime; %q needs a new session", held, group)
	case a.pending:
		a.mu.Unlock()
		return nil, errors.New("an access request is already waiting for the user")
	}
	a.pending = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.pending = false
		a.mu.Unlock()
	}()

	log := slog.With("session_id", a.SessionID, "sandbox", a.Sandbox, "group", group)
	log.Info("sandbox access requested")
	approved, err := a.Ask(ctx, AccessRequest{SessionID: a.SessionID, Sandbox: a.Sandbox, Group: group, Label: def.Label, Targets: aliases(def), Reason: reason})
	if err != nil {
		log.Warn("sandbox access request ended without a decision", "error", err)
		return nil, err
	}
	if !approved {
		log.Info("sandbox access denied")
		return nil, fmt.Errorf("the user denied access to %q", group)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, errors.New("this session is closed")
	}
	// Saved before it takes effect: a grant lost in a crash could otherwise
	// be followed by one for a different group.
	if err := writeGrant(a.file, Decision{Approved: true, Group: group}); err != nil {
		log.Error("sandbox access grant not saved", "error", err)
		return nil, errors.New("the grant could not be saved")
	}
	a.group = group
	log.Info("sandbox access granted", "targets", aliases(def))
	return aliases(def), nil
}

func writeGrant(file string, d Decision) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".grant-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// Connect opens a granted target. It is the gateway's Target.
func (a *Access) Connect(ctx context.Context, alias string) (net.Conn, error) {
	a.mu.Lock()
	address, ok := a.Groups[a.group].Targets[alias]
	closed := a.closed
	a.mu.Unlock()
	if closed || !ok {
		return nil, fmt.Errorf("%s is not granted to this session; request its access group first", alias)
	}
	conn, err := a.Dial(ctx, address)
	if err != nil {
		slog.Warn("sandbox target unreachable", "session_id", a.SessionID, "target", alias, "error", err)
		var notReady *NotReadyError
		if errors.As(err, &notReady) {
			return nil, notReady
		}
		return nil, fmt.Errorf("%s is unreachable", alias)
	}
	tracked := &trackedConn{Conn: conn, access: a}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		conn.Close()
		return nil, errors.New("this session is closed")
	}
	a.conns[tracked] = struct{}{}
	return tracked, nil
}

// Close ends the session's open target connections and refuses new ones.
func (a *Access) Close() {
	a.mu.Lock()
	a.closed = true
	conns := a.conns
	a.conns = map[net.Conn]struct{}{}
	a.mu.Unlock()
	for conn := range conns {
		conn.Close()
	}
}

type trackedConn struct {
	net.Conn
	access *Access
}

func (c *trackedConn) Close() error {
	c.access.mu.Lock()
	delete(c.access.conns, c)
	c.access.mu.Unlock()
	return c.Conn.Close()
}

func (c *trackedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}
