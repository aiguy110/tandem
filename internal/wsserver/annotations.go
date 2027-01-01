package wsserver

import (
	"errors"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

var annotationCommands = commands{
	"add_annotation":    {run: (*connection).addAnnotation, remoteReply: (*connection).projectAnnotations},
	"update_annotation": {run: (*connection).updateAnnotation, remoteReply: (*connection).projectAnnotations},
	"delete_annotation": {run: (*connection).deleteAnnotation, remoteReply: (*connection).projectAnnotations},
	"clear_annotations": {run: (*connection).clearAnnotations, remoteReply: (*connection).projectAnnotations},
}

type annotationFields struct {
	Role    string `json:"role"`
	Quote   string `json:"quote"`
	Comment string `json:"comment"`
}

//wire:command add_annotation
type addAnnotationCommand struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	Role      string `json:"role"`
	Quote     string `json:"quote"`
	Comment   string `json:"comment"`
	anyCommand
}

//wire:command update_annotation
type updateAnnotationCommand struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	Comment   string `json:"comment"`
	anyCommand
}

//wire:command delete_annotation
type deleteAnnotationCommand struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	anyCommand
}

// commandAnnotationAck broadcasts a mutation to every local subscriber and
// also returns the resulting snapshot in the correlated reply. The latter is
// required across federation, where live events and command results use
// independent delivery paths.
func (c *connection) commandAnnotationAck(m clientMessage, sessionID string) {
	annotations, err := c.server.annotationSnapshot(sessionID)
	if err != nil {
		slog.Error("annotation mutation persisted but snapshot could not be loaded", "type", m.T, "session_id", sessionID, "error", err)
		c.commandError(m, err)
		return
	}
	c.server.broadcastAnnotationSnapshot(sessionID, annotations)
	c.send(ackMessage{reply: replyTo(m), SessionID: &sessionID, Annotations: annotations})
}

func (h *Handler) annotationSnapshot(sessionID string) ([]store.Annotation, error) {
	annotations, err := h.opts.Registry.ListAnnotations(sessionID)
	if err != nil {
		return nil, err
	}
	if annotations == nil {
		annotations = []store.Annotation{}
	}
	return annotations, nil
}

func (h *Handler) broadcastAnnotationSnapshot(sessionID string, annotations []store.Annotation) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		c.mu.Lock()
		_, subscribed := c.subs[sessionID]
		c.mu.Unlock()
		if subscribed {
			c.send(annotationsMessage{sessionRef: sessionRef{sessionID}, Annotations: annotations})
		}
	}
}

func (c *connection) addAnnotation(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	now := time.Now().UnixMilli()
	ann := store.Annotation{
		ID:        "ann-" + randHex(8),
		SessionID: sess.ID,
		Seq:       m.Seq,
		Role:      m.Role,
		Quote:     m.Quote,
		Comment:   m.Comment,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := c.server.opts.Registry.UpsertAnnotation(ann); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAnnotationAck(m, sess.ID)
}

func (c *connection) updateAnnotation(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	annotations, err := c.server.opts.Registry.ListAnnotations(sess.ID)
	if err != nil {
		c.commandError(m, err)
		return
	}
	var found *store.Annotation
	for i := range annotations {
		if annotations[i].ID == m.ID {
			found = &annotations[i]
			break
		}
	}
	if found == nil {
		c.commandError(m, errors.New("no such annotation: "+m.ID))
		return
	}
	found.Comment = m.Comment
	found.UpdatedAt = time.Now().UnixMilli()
	if err := c.server.opts.Registry.UpsertAnnotation(*found); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAnnotationAck(m, sess.ID)
}

func (c *connection) deleteAnnotation(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if err := c.server.opts.Registry.DeleteAnnotation(m.ID); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAnnotationAck(m, sess.ID)
}

func (c *connection) clearAnnotations(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if _, err := c.server.opts.Registry.ClearAnnotations(sess.ID); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAnnotationAck(m, sess.ID)
}

// projectAnnotations follows a remote annotation mutation, which returns the
// authoritative list as part of its correlated reply. Live broadcasts normally
// carry the same state, but a federation event and command result travel on
// independent paths and the result may overtake (or outlive) the event. Project
// the returned state as an ordinary annotations message so the requesting
// parent UI cannot remain stale while the child UI has already updated.
func (c *connection) projectAnnotations(m clientMessage, hostID string, envelope hostMessage) {
	annotations, ok := envelope["annotations"]
	if !ok {
		return
	}
	c.sendHost(hostMessage{
		"t":           "annotations",
		"sessionId":   envelope["sessionId"],
		"agentId":     envelope["agentId"],
		"hostId":      hostID,
		"annotations": annotations,
	})
	slog.Debug("projected remote annotation mutation result", "type", m.T, "host_id", hostID, "session_id", m.SessionID)
}
