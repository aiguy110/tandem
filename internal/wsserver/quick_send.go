package wsserver

import (
	"errors"
	"log/slog"
	"regexp"
	"strings"

	"github.com/aiguy110/tandem/internal/store"
)

// QuickSend serves the quick-send commands (docs/ws-protocol.md, "Quick
// send"): queueing a user message in a local paddler's inbox, and this
// daemon's record of the user's targets.
type QuickSend interface {
	QuickSend(slug, id, text string) (inserted bool, err error)
	QuickSendState(id string) (string, error)
	QuickSendPrefs() (store.QuickSendPrefs, error)
	SetQuickSendDefault(target string) error
	NoteQuickSendUsed(target string) error
}

const (
	maxQuickSendText   = 64 << 10
	maxQuickSendTarget = 256
)

var quickSendIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (c *connection) handleQuickSend(m clientMessage) {
	svc := c.server.opts.QuickSend
	if svc == nil {
		c.commandError(m, errors.New("quick send is unavailable"))
		return
	}
	if m.T != "quick_send" && m.FederationOrigin != "" {
		// Target preferences belong to the user of the daemon they browse.
		c.commandError(m, errors.New("quick-send preferences are only available on their own host"))
		return
	}
	log := slog.With("connection_id", c.id, "type", m.T, "origin", m.FederationOrigin)
	switch m.T {
	case "quick_send":
		switch {
		case !quickSendIDPattern.MatchString(m.ID):
			c.commandError(m, errors.New("id must be 1-128 letters, digits, - or _"))
			return
		case m.Slug == "":
			c.commandError(m, errors.New("slug is required"))
			return
		case strings.TrimSpace(m.Text) == "":
			c.commandError(m, errors.New("text is required"))
			return
		case len(m.Text) > maxQuickSendText:
			c.commandError(m, errors.New("quick-send text is limited to 64 KiB"))
			return
		}
		log = log.With("event_id", m.ID, "paddler", m.Slug)
		inserted, err := svc.QuickSend(m.Slug, m.ID, m.Text)
		if err != nil {
			log.Warn("quick send rejected", "error", err)
			c.commandError(m, err)
			return
		}
		state := "pending"
		if !inserted {
			// A resend after a lost ack: report what became of the original.
			if state, err = svc.QuickSendState(m.ID); err != nil {
				log.Warn("quick send duplicate state lookup failed", "error", err)
				c.commandError(m, err)
				return
			}
			log.Info("quick send duplicate reconciled", "state", state)
		}
		c.send(withCorr(map[string]any{"t": "ack", "ok": true, "id": m.ID, "slug": m.Slug, "state": state}, m.CorrID))
		return
	case "get_quick_send":
		c.sendQuickSendPrefs(m)
		return
	case "set_quick_send_default", "quick_send_used":
		if len(m.Target) > maxQuickSendTarget || (m.T == "quick_send_used" && m.Target == "") {
			c.commandError(m, errors.New("target must be a non-empty <hostId>/<slug> key of at most 256 bytes"))
			return
		}
		var err error
		if m.T == "set_quick_send_default" {
			err = svc.SetQuickSendDefault(m.Target)
		} else {
			err = svc.NoteQuickSendUsed(m.Target)
		}
		if err != nil {
			log.Warn("quick-send preference not saved", "error", err)
			c.commandError(m, err)
			return
		}
		log.Info("quick-send preference saved", "target", m.Target)
		c.commandAck(m, "")
		c.server.broadcastQuickSendPrefs()
	}
}

func (c *connection) sendQuickSendPrefs(m clientMessage) {
	prefs, err := c.server.opts.QuickSend.QuickSendPrefs()
	if err != nil {
		c.commandError(m, err)
		return
	}
	c.send(withCorr(quickSendPrefsEnvelope(prefs), m.CorrID))
}

func quickSendPrefsEnvelope(prefs store.QuickSendPrefs) map[string]any {
	return map[string]any{"t": "quick_send_prefs", "default": prefs.Default, "recent": prefs.Recent}
}

func (h *Handler) broadcastQuickSendPrefs() {
	prefs, err := h.opts.QuickSend.QuickSendPrefs()
	if err != nil {
		slog.Warn("quick-send preferences broadcast failed", "error", err)
		return
	}
	h.broadcast(quickSendPrefsEnvelope(prefs), nil)
}

// BroadcastQuickSendStatus reports what became of a quick-send item. The
// federation bridge stamps this host's id on it for a parent's browsers.
func (h *Handler) BroadcastQuickSendStatus(id, slug, outcome string) {
	h.broadcast(map[string]any{"t": "quick_send_status", "id": id, "slug": slug, "outcome": outcome}, nil)
}
