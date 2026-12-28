package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/aiguy110/tandem/internal/notifications"
)

const (
	cardPrefix   = "sandbox:"
	accessCard   = cardPrefix + "access:"
	signInCard   = cardPrefix + "signin:"
	actionAllow  = "allow"
	actionDeny   = "deny"
	actionSignIn = "dismiss"
)

// Cards puts sandbox questions to the user as notifications, which this host
// and its parents show. Agents have no way to answer one.
type Cards struct {
	Center *notifications.Center
	// SessionName returns a session's display name.
	SessionName func(id string) string

	mu      sync.Mutex
	pending map[string]chan bool
}

// IsNotification reports whether id names one of these cards.
func IsNotification(id string) bool { return strings.HasPrefix(id, cardPrefix) }

// Ask shows an access request and waits for the decision.
func (c *Cards) Ask(ctx context.Context, req AccessRequest) (bool, error) {
	id := accessCard + req.SessionID
	answer := make(chan bool, 1)
	c.mu.Lock()
	if c.pending == nil {
		c.pending = map[string]chan bool{}
	}
	if c.pending[id] != nil {
		c.mu.Unlock()
		return false, errors.New("an access request is already waiting for the user")
	}
	c.pending[id] = answer
	c.mu.Unlock()
	name := req.SessionID
	if c.SessionName != nil {
		name = c.SessionName(req.SessionID)
	}
	c.Center.Upsert(notifications.Notification{
		ID: id, Severity: "attention",
		Title: fmt.Sprintf("Allow %s access to %s?", name, req.Label),
		Message: fmt.Sprintf("Sandbox %s, targets: %s. The session keeps this access until it closes and cannot get any other.\nAgent-provided reason (untrusted): %s",
			req.Sandbox, strings.Join(req.Targets, ", "), req.Reason),
		Actions: []notifications.Action{{ID: actionAllow, Label: "Allow", Primary: true}, {ID: actionDeny, Label: "Deny"}},
	})
	select {
	case approved := <-answer:
		return approved, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.Center.Resolve(id, "expired")
		return false, errors.New("the session closed before the user decided")
	}
}

// SignIn shows the link that signs a sandbox's Tailscale client in, or
// removes that card when url is empty.
func (c *Cards) SignIn(sandbox, url string) {
	id := signInCard + sandbox
	if url == "" {
		c.Center.Resolve(id, "done")
		return
	}
	c.Center.Upsert(notifications.Notification{
		ID: id, Severity: "attention",
		Title:   fmt.Sprintf("Sign sandbox %s in to Tailscale", sandbox),
		Message: "Its sessions cannot reach their targets until this is done. Sign in, or on a Headscale server without web sign-in follow the page's instructions: " + url,
		Actions: []notifications.Action{{ID: actionSignIn, Label: "Dismiss"}},
	})
}

// HandleAction applies the user's click on a card.
func (c *Cards) HandleAction(_ context.Context, id, action string) (string, error) {
	if strings.HasPrefix(id, signInCard) && action == actionSignIn {
		c.Center.Resolve(id, "dismissed")
		return "", nil
	}
	if action != actionAllow && action != actionDeny {
		return "", fmt.Errorf("unknown action %q", action)
	}
	c.mu.Lock()
	answer := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if answer == nil {
		c.Center.Resolve(id, "expired")
		return "", errors.New("this access request is no longer pending")
	}
	approved := action == actionAllow
	resolution := "denied"
	if approved {
		resolution = "approved"
	}
	slog.Info("sandbox access decided by the user", "session_id", strings.TrimPrefix(id, accessCard), "approved", approved)
	c.Center.Resolve(id, resolution)
	answer <- approved
	return "", nil
}
