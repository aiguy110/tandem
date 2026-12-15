package wsserver

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/newreposession"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

// QuickSend serves the quick-send commands (docs/ws-protocol.md, "Quick
// send"): queueing a user message in a local paddler's inbox, and this
// daemon's record of the user's targets.
type QuickSend interface {
	QuickSend(slug, id, text string, files []orchestration.QuickSendAttachment) (inserted bool, err error)
	QuickSendState(id string) (string, error)
	QuickSendPrefs() (store.QuickSendPrefs, error)
	SetQuickSendDefault(target string) error
	NoteQuickSendUsed(target string) error
}

const (
	maxQuickSendText   = 64 << 10
	maxQuickSendTarget = 256
	// Attached files travel inline in the message, under the WS read limit.
	maxQuickSendFiles     = 10
	maxQuickSendFileBytes = 20 << 20
	maxQuickSendFileName  = 255
	maxQuickSendStateIDs  = 100
)

// quickSendAttachment is one file attached to a quick_send.
type quickSendAttachment struct {
	Name     string `json:"name"`
	MIMEType string `json:"mimeType,omitempty"`
	DataB64  string `json:"dataB64"`
}

// decodeQuickSendFiles validates and decodes a quick_send's attachments.
func decodeQuickSendFiles(in []quickSendAttachment) ([]orchestration.QuickSendAttachment, error) {
	if len(in) > maxQuickSendFiles {
		return nil, fmt.Errorf("quick send takes at most %d attachments", maxQuickSendFiles)
	}
	files := make([]orchestration.QuickSendAttachment, 0, len(in))
	total, images := 0, 0
	for _, a := range in {
		if strings.TrimSpace(a.Name) == "" || len(a.Name) > maxQuickSendFileName {
			return nil, errors.New("attachment name must be 1-255 bytes")
		}
		data, err := base64.StdEncoding.DecodeString(a.DataB64)
		if err != nil {
			return nil, fmt.Errorf("attachment %q is not valid base64", a.Name)
		}
		if total += len(data); total > maxQuickSendFileBytes {
			return nil, errors.New("quick-send attachments are limited to 20 MiB in total")
		}
		if assets.IsPromptImageMIME(a.MIMEType) {
			if images++; images > assets.MaxPromptImages {
				return nil, fmt.Errorf("quick send takes at most %d images", assets.MaxPromptImages)
			}
			if len(data) > assets.MaxAssetBytes {
				return nil, fmt.Errorf("image %q exceeds the 10 MiB limit", a.Name)
			}
		}
		files = append(files, orchestration.QuickSendAttachment{Name: a.Name, MIMEType: a.MIMEType, Data: data})
	}
	return files, nil
}

var quickSendIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (c *connection) handleQuickSend(m clientMessage) {
	svc := c.server.opts.QuickSend
	if svc == nil {
		c.commandError(m, errors.New("quick send is unavailable"))
		return
	}
	if m.T != "quick_send" && m.T != "quick_send_states" && m.FederationOrigin != "" {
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
		case strings.TrimSpace(m.Text) == "" && len(m.Attachments) == 0:
			c.commandError(m, errors.New("text or an attachment is required"))
			return
		case len(m.Text) > maxQuickSendText:
			c.commandError(m, errors.New("quick-send text is limited to 64 KiB"))
			return
		case m.FederationOrigin != "" && len(newreposession.Parse(m.Text)) > 0 && !c.server.originIsAdmin(m.FederationOrigin):
			// Spawn references resolve at delivery on this host, so they
			// need the access a relayed prompt needs to spawn here.
			log.Warn("quick send with spawn references refused for relayed send without admin access")
			c.commandError(m, fmt.Errorf("spawning agents from a quick send needs admin access on this host, which %s lacks", m.FederationOrigin))
			return
		}
		log = log.With("event_id", m.ID, "paddler", m.Slug)
		files, err := decodeQuickSendFiles(m.Attachments)
		if err != nil {
			log.Warn("quick send attachments rejected", "attachments", len(m.Attachments), "error", err)
			c.commandError(m, err)
			return
		}
		inserted, err := svc.QuickSend(m.Slug, m.ID, m.Text, files)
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
	case "quick_send_states":
		// A browser that missed quick_send_status broadcasts (asleep, offline)
		// reconciles the messages it still shows as unsettled.
		if len(m.IDs) > maxQuickSendStateIDs {
			c.commandError(m, fmt.Errorf("at most %d ids", maxQuickSendStateIDs))
			return
		}
		states := make(map[string]string, len(m.IDs))
		for _, id := range m.IDs {
			if !quickSendIDPattern.MatchString(id) {
				c.commandError(m, errors.New("ids must be 1-128 letters, digits, - or _"))
				return
			}
			state, err := svc.QuickSendState(id)
			if err != nil {
				log.Warn("quick send state lookup failed", "event_id", id, "error", err)
				c.commandError(m, err)
				return
			}
			if state != "" {
				states[id] = state
			}
		}
		log.Info("quick send states reconciled", "requested", len(m.IDs), "known", len(states))
		c.send(withCorr(map[string]any{"t": "quick_send_states", "states": states}, m.CorrID))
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
