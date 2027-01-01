package wsserver

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"maps"

	"github.com/aiguy110/tandem/internal/artifacts"
)

var artifactCommands = commands{
	"list_artifacts":          {run: (*connection).handleArtifacts, parallelForward: true},
	"list_artifact_revisions": {run: (*connection).handleArtifacts, parallelForward: true},
	"get_artifact_revision":   {run: (*connection).handleArtifacts, parallelForward: true},
	"get_asset":               {run: (*connection).getAsset},
	"has_upload_directory":    {run: (*connection).handleUploadStorage},
	"save_upload":             {run: (*connection).handleUploadStorage},
	"put_asset":               {run: (*connection).handleUploadStorage},
}

type artifactFields struct {
	AssetID  string `json:"assetId"`
	MIMEType string `json:"mimeType"`
}

//wire:command list_artifacts
type listArtifactsCommand struct {
	Limit int `json:"limit,omitempty"`
	hostCommand
}

//wire:command list_artifact_revisions
type listArtifactRevisionsCommand struct {
	ArtifactID string `json:"artifactId"`
	hostCommand
}

// Artifacts is this host's artifact revision store (internal/artifacts).
type Artifacts interface {
	Gallery(ctx context.Context, query string, limit int) ([]artifacts.Revision, error)
	Revisions(ctx context.Context, artifactID string) ([]artifacts.Revision, error)
	Content(ctx context.Context, artifactID, revision string) ([]byte, artifacts.Revision, error)
}

// handleArtifacts serves the artifacts gallery (the latest revision of every
// artifact), one artifact's revisions, and one revision's content. Browsers
// fetch local content from the HTTP artifact route; get_artifact_revision
// exists so a parent can fetch a federated host's revision over the tunnel.
func (c *connection) handleArtifacts(m clientMessage) {
	svc := c.server.opts.Artifacts
	ctx := context.Background()
	log := slog.With("type", m.T, "connection_id", c.id, "artifact_id", m.ArtifactID, "revision", m.Revision)
	unavailable := errors.New("artifacts are unavailable")
	switch m.T {
	case "list_artifacts":
		out := artifactsMessage{reply: replyTo(m), ArtifactID: m.ArtifactID}
		var list []artifacts.Revision
		err := unavailable
		if svc != nil {
			list, err = svc.Gallery(ctx, m.Query, m.Limit)
		}
		if err != nil {
			log.Warn("list artifacts failed", "error", err)
			out.Error = err.Error()
			c.send(out)
			return
		}
		out.Artifacts = make([]galleryArtifact, len(list))
		for i, rev := range list {
			out.Artifacts[i] = galleryArtifact{SessionID: rev.SessionID, SessionName: rev.SessionName, Artifact: artifactEvent{Kind: artifacts.EventKind, Revision: rev}}
		}
		log.Debug("served artifacts gallery", "artifacts", len(list))
		c.send(out)
	case "list_artifact_revisions":
		out := artifactRevisionsMessage{reply: replyTo(m), ArtifactID: m.ArtifactID}
		err := unavailable
		if svc != nil {
			out.Revisions, err = svc.Revisions(ctx, m.ArtifactID)
		}
		if err != nil {
			log.Info("list artifact revisions failed", "error", err)
			out.Revisions, out.Error = nil, err.Error()
		}
		c.send(out)
	case "get_artifact_revision":
		out := hostMessage{"t": "artifact_revision"}
		if m.ArtifactID != "" {
			out["artifactId"] = m.ArtifactID
		}
		if svc == nil {
			out["error"] = unavailable.Error()
		} else if data, rev, err := svc.Content(ctx, m.ArtifactID, m.Revision); err != nil {
			log.Info("artifact revision lookup failed", "error", err)
			out["error"] = "artifact revision not found"
		} else {
			out["revision"], out["mimeType"], out["data"] = rev.Revision, rev.MIMEType, base64.StdEncoding.EncodeToString(data)
		}
		c.sendHost(out.answering(m.CorrID))
	}
}

// getAsset answers with one stored image inline. Like renderMessageAudio, only
// a parent reaching a federated agent uses this path.
func (c *connection) getAsset(m clientMessage) {
	reply := func(extra hostMessage) {
		envelope := hostMessage{"t": "asset", "sessionId": m.SessionID, "assetId": m.AssetID}
		maps.Copy(envelope, extra)
		c.sendHost(envelope.answering(m.CorrID))
	}
	if m.SessionID == "" || m.AssetID == "" {
		reply(hostMessage{"error": "sessionId and assetId are required"})
		return
	}
	if c.server.opts.Asset == nil {
		reply(hostMessage{"error": "asset storage is not configured"})
		return
	}
	stored, err := c.server.opts.Asset(m.SessionID, m.AssetID)
	if err != nil {
		slog.Info("asset lookup failed", "session_id", m.SessionID, "asset_id", m.AssetID, "error", err)
		reply(hostMessage{"error": "asset not found"})
		return
	}
	reply(hostMessage{"mimeType": stored.MIMEType, "data": base64.StdEncoding.EncodeToString(stored.Data)})
}

func (c *connection) handleUploadStorage(m clientMessage) {
	reply := func(extra hostMessage) {
		envelope := hostMessage{"t": m.T, "sessionId": m.SessionID}
		maps.Copy(envelope, extra)
		c.sendHost(envelope.answering(m.CorrID))
	}
	if m.SessionID == "" {
		reply(hostMessage{"error": "sessionId is required"})
		return
	}
	switch m.T {
	case "has_upload_directory":
		if c.server.opts.HasUploadDirectory == nil {
			reply(hostMessage{"error": "workspace uploads are not configured"})
			return
		}
		configured, err := c.server.opts.HasUploadDirectory(m.SessionID)
		if err != nil {
			reply(hostMessage{"error": err.Error()})
			return
		}
		reply(hostMessage{"configured": configured})
	case "save_upload", "put_asset":
		data, err := base64.StdEncoding.DecodeString(m.BytesB64)
		if err != nil {
			reply(hostMessage{"error": "invalid upload data"})
			return
		}
		if m.T == "save_upload" {
			if c.server.opts.SaveUpload == nil {
				reply(hostMessage{"error": "workspace uploads are not configured"})
				return
			}
			path, err := c.server.opts.SaveUpload(m.SessionID, m.Name, data)
			if err != nil {
				reply(hostMessage{"error": err.Error()})
				return
			}
			reply(hostMessage{"path": path})
			return
		}
		if c.server.opts.PutAsset == nil {
			reply(hostMessage{"error": "asset storage is not configured"})
			return
		}
		stored, err := c.server.opts.PutAsset(m.SessionID, data, m.MIMEType)
		if err != nil {
			reply(hostMessage{"error": err.Error()})
			return
		}
		reply(hostMessage{"assetId": stored.AssetID, "mimeType": stored.MIMEType, "size": stored.Size})
	}
}
