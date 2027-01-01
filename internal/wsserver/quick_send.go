package wsserver

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"

	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/newreposession"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/store"
)

var quickSendCommands = commands{
	"quick_send":             {run: (*connection).handleQuickSend},
	"quick_send_launch":      {run: (*connection).handleQuickSend},
	"quick_send_states":      {run: (*connection).handleQuickSend, parallelForward: true},
	"quick_send_upload":      {run: (*connection).handleQuickSend},
	"get_quick_send":         {run: (*connection).handleQuickSend},
	"set_quick_send_default": {run: (*connection).handleQuickSend},
	"quick_send_used":        {run: (*connection).handleQuickSend},
}

type quickSendFields struct {
	// Target is a quick-send target key, "<hostId>/<slug>".
	Target string `json:"target,omitempty"`
	// quick_send_upload: a chunk (BytesB64) of upload UploadID at Offset.
	UploadID string `json:"uploadId,omitempty"`
	Offset   int64  `json:"offset,omitempty"`
}

//wire:command quick_send
type quickSendCommand struct {
	ID          string                `json:"id"`
	Slug        string                `json:"slug"`
	Text        string                `json:"text"`
	Attachments []quickSendAttachment `json:"attachments,omitempty"`
	hostCommand
}

// A quick_send that starts a session of its own with these settings.
//
//wire:command quick_send_launch
type quickSendLaunchCommand struct {
	ID          string                `json:"id"`
	Slug        string                `json:"slug"`
	Text        string                `json:"text"`
	Settings    paddler.Settings      `json:"settings"`
	Attachments []quickSendAttachment `json:"attachments,omitempty"`
	hostCommand
}

//wire:command quick_send_states
type quickSendStatesCommand struct {
	IDs []string `json:"ids" ts:"nonnull"`
	hostCommand
}

//wire:command set_quick_send_default quick_send_used
type quickSendTargetCommand struct {
	Target string `json:"target"`
	anyCommand
}

// QuickSend serves the quick-send commands (docs/ws-protocol.md, "Quick
// send"): queueing a user message in a local paddler's inbox, and this
// daemon's record of the user's targets.
type QuickSend interface {
	QuickSend(slug, id, text string, files []orchestration.QuickSendAttachment, overrides *orchestration.SessionOverrides) (inserted bool, err error)
	WriteQuickSendUpload(uploadID string, offset int64, r io.Reader) (size int64, err error)
	QuickSendState(id string) (string, error)
	QuickSendPrefs() (store.QuickSendPrefs, error)
	SetQuickSendDefault(target string) error
	NoteQuickSendUsed(target string) error
}

const (
	maxQuickSendText   = 64 << 10
	maxQuickSendTarget = 256
	// Attached files are uploaded first (POST /api/quick-send/uploads, or
	// quick_send_upload chunks from a federated parent) and named by id.
	maxQuickSendFiles    = 10
	maxQuickSendFileName = 255
	maxQuickSendStateIDs = 100
)

// quickSendAttachment is one file attached to a quick_send.
type quickSendAttachment struct {
	Name     string `json:"name"`
	MIMEType string `json:"mimeType,omitempty"`
	UploadID string `json:"uploadId"`
}

// quickSendFiles validates a quick_send's attachments. An image too large to
// be a prompt image is delivered as a workspace file instead.
func quickSendFiles(in []quickSendAttachment) ([]orchestration.QuickSendAttachment, error) {
	if len(in) > maxQuickSendFiles {
		return nil, fmt.Errorf("quick send takes at most %d attachments", maxQuickSendFiles)
	}
	files := make([]orchestration.QuickSendAttachment, 0, len(in))
	images := 0
	for _, a := range in {
		if strings.TrimSpace(a.Name) == "" || len(a.Name) > maxQuickSendFileName {
			return nil, errors.New("attachment name must be 1-255 bytes")
		}
		if a.UploadID == "" {
			return nil, fmt.Errorf("attachment %q has no uploadId", a.Name)
		}
		if assets.IsPromptImageMIME(a.MIMEType) {
			if images++; images > assets.MaxPromptImages {
				return nil, fmt.Errorf("quick send takes at most %d images", assets.MaxPromptImages)
			}
		}
		files = append(files, orchestration.QuickSendAttachment{Name: a.Name, MIMEType: a.MIMEType, UploadID: a.UploadID})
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
	if m.T != "quick_send" && m.T != "quick_send_launch" && m.T != "quick_send_states" && m.T != "quick_send_upload" && m.FederationOrigin != "" {
		// Target preferences belong to the user of the daemon they browse.
		c.commandError(m, errors.New("quick-send preferences are only available on their own host"))
		return
	}
	log := slog.With("connection_id", c.id, "type", m.T, "origin", m.FederationOrigin)
	switch m.T {
	case "quick_send", "quick_send_launch":
		// quick_send_launch carries settings for the session. It is a command
		// of its own so that federation asks admin access for it, and a host
		// too old for the settings refuses it instead of ignoring them.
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
		files, err := quickSendFiles(m.Attachments)
		if err != nil {
			log.Warn("quick send attachments rejected", "attachments", len(m.Attachments), "error", err)
			c.commandError(m, err)
			return
		}
		var overrides *orchestration.SessionOverrides
		if m.T == "quick_send_launch" {
			if m.Settings == nil || c.server.opts.Paddlers == nil {
				c.commandError(m, errors.New("settings are required"))
				return
			}
			if overrides, err = c.server.opts.Paddlers.SessionOverrides(*m.Settings); err != nil {
				log.Warn("quick-send session settings rejected", "error", err)
				c.commandError(m, err)
				return
			}
			if m.Settings.Launch != nil {
				// The settings may have become a new launch profile.
				c.server.broadcastProfiles(m.T)
			}
		}
		inserted, err := svc.QuickSend(m.Slug, m.ID, m.Text, files, overrides)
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
		c.send(ackMessage{reply: replyTo(m), OK: ptr(true), ID: m.ID, Slug: m.Slug, State: &state})
		return
	case "quick_send_upload":
		// One chunk of a file a federated parent relays for a quick send.
		data, err := base64.StdEncoding.DecodeString(m.BytesB64)
		if err != nil {
			c.sendHost(hostMessage{"t": m.T, "error": "invalid upload data"}.answering(m.CorrID))
			return
		}
		size, err := svc.WriteQuickSendUpload(m.UploadID, m.Offset, bytes.NewReader(data))
		if err != nil {
			log.Warn("quick-send upload chunk rejected", "upload_id", m.UploadID, "offset", m.Offset, "bytes", len(data), "error", err)
			c.sendHost(hostMessage{"t": m.T, "error": err.Error()}.answering(m.CorrID))
			return
		}
		c.sendHost(hostMessage{"t": m.T, "uploadId": m.UploadID, "size": size}.answering(m.CorrID))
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
		c.send(quickSendStatesMessage{reply: replyTo(m), States: states})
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
	c.send(quickSendPrefsMessage{reply: replyTo(m), QuickSendPrefs: prefs})
}

func (h *Handler) broadcastQuickSendPrefs() {
	prefs, err := h.opts.QuickSend.QuickSendPrefs()
	if err != nil {
		slog.Warn("quick-send preferences broadcast failed", "error", err)
		return
	}
	h.broadcast(quickSendPrefsMessage{QuickSendPrefs: prefs}, nil)
}

// BroadcastQuickSendStatus reports what became of a quick-send item. The
// federation bridge stamps this host's id on it for a parent's browsers.
func (h *Handler) BroadcastQuickSendStatus(id, slug, outcome string) {
	h.broadcast(quickSendStatusMessage{ID: id, Slug: slug, Outcome: outcome}, nil)
}
