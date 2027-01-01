package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// openArtifacts opens the artifacts.
func (d *server) openArtifacts(ctx context.Context) error {
	artifactRepo, err := artifacts.OpenRepo(filepath.Join(d.cfg.Home, "artifacts.git"))
	if err != nil {
		// Artifacts are optional: the rest of the daemon works without git.
		slog.Error("artifact revision repository unavailable; artifacts disabled", "error", err)
		artifactRepo = nil
	}
	d.artifactService = artifacts.New(artifacts.Options{
		Token: d.token, Repo: artifactRepo, Sessions: artifactSessions{d.agents},
		ResolvePublisher: func(id string) (artifacts.Publisher, error) {
			return artifactPublisher(d.db, d.agents, d.automationService, id)
		},
		Changed: d.dashboardChanged.notify,
		SessionName: func(id string) string {
			if sess, lookupErr := d.db.Session(id); lookupErr == nil && sess != nil {
				return sess.Name
			}
			return ""
		},
	})
	go importLegacyArtifacts(ctx, d.db, d.assetStore, d.artifactService)
	d.routes.prefix(artifacts.Path, d.artifactService.ServeHTTP)
	d.clientOptions.Artifacts = d.artifactService
	// A federated session's artifacts live in its host's repository.
	d.httpOptions.ArtifactContent = func(reqCtx context.Context, sessionID, artifactID, revision string) ([]byte, error) {
		if hostID, _, ok := wsserver.SplitRemoteSessionID(sessionID); ok {
			return remoteArtifactRevision(reqCtx, d.federationService, hostID, artifactID, revision)
		}
		data, _, err := d.artifactService.Content(reqCtx, artifactID, revision)
		return data, err
	}
	return nil
}

// importLegacyArtifacts gives artifacts published before revisions existed a
// history in the revision repository (see artifacts.Service.ImportLegacy).
func importLegacyArtifacts(ctx context.Context, db *store.Store, assetStore *assets.Store, svc *artifacts.Service) {
	events, err := db.EventsOfKindAcrossSessions(artifacts.EventKind, 100000)
	if err != nil {
		slog.Warn("legacy artifact scan failed", "error", err)
		return
	}
	legacy := make([]artifacts.LegacyEvent, 0)
	// Oldest first, so an artifact's first publisher owns its revision.
	for i := len(events) - 1; i >= 0; i-- {
		if !strings.Contains(events[i].Payload, `"revision"`) {
			legacy = append(legacy, artifacts.LegacyEvent{SessionID: events[i].SessionID, Payload: []byte(events[i].Payload)})
		}
	}
	if len(legacy) == 0 {
		return
	}
	svc.ImportLegacy(ctx, legacy, func(sessionID, assetID string) ([]byte, error) {
		stored, err := assetStore.Get(sessionID, assetID)
		return stored.Data, err
	})
}

func artifactPublisher(db *store.Store, agents *registry.Registry, scripts *automation.Service, id string) (artifacts.Publisher, error) {
	var publisher artifacts.Publisher
	slug, run := scripts.ActiveRun(id)
	if !run {
		sess := agents.Get(id)
		if sess == nil {
			return publisher, errors.New("invalid: no such session or active script run")
		}
		publisher.Sandboxed = sess.Spec.Workspace.Kind == workspace.KindSandbox
		publisher.Transcript = id
		var err error
		slug, err = db.PaddlerSlugForSession(id)
		if err != nil {
			return publisher, err
		}
	}
	if slug != "" {
		row, err := db.PaddlerByRef(slug)
		if err != nil {
			return publisher, err
		}
		if row == nil || row.Status == "archived" {
			return publisher, errors.New("invalid: publishing paddler is not registered or is archived")
		}
		publisher.Owner = artifacts.PaddlerOwner(row.Slug, row.CreatedAt)
		former, err := db.FormerPaddlerSlugs(row.Slug)
		if err != nil {
			return publisher, err
		}
		for _, slug := range former {
			publisher.FormerOwners = append(publisher.FormerOwners, artifacts.PaddlerOwner(slug, row.CreatedAt))
		}
	}
	return publisher, nil
}

// artifactSessions appends artifact events to live sessions' transcripts.
type artifactSessions struct{ agents *registry.Registry }

func (s artifactSessions) AppendEvent(sessionID string, ev eventlog.Event) error {
	sess := s.agents.Get(sessionID)
	if sess == nil {
		return errors.New("invalid: no such session " + sessionID)
	}
	_, err := sess.AppendEvent(ev)
	return err
}

// remoteArtifactRevision fetches one artifact revision from the host that
// owns it, base64-encoded over the tunnel like remoteAsset.
func remoteArtifactRevision(ctx context.Context, svc *federation.Service, hostID, artifactID, revision string) ([]byte, error) {
	if svc == nil {
		return nil, errors.New("remote hosts are unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	payload, err := json.Marshal(map[string]any{"t": "get_artifact_revision", "artifactId": artifactID, "revision": revision})
	if err != nil {
		return nil, err
	}
	response, err := svc.Call(ctx, hostID, payload)
	if err != nil {
		slog.Warn("remote artifact revision fetch failed", "host_id", hostID, "artifact_id", artifactID, "revision", revision, "error", err)
		return nil, err
	}
	var envelope struct {
		Error string `json:"error"`
		Data  string `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return nil, fmt.Errorf("remote host returned invalid artifact response: %w", err)
	}
	if envelope.Error != "" {
		return nil, errors.New(envelope.Error)
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		return nil, fmt.Errorf("remote host returned undecodable artifact: %w", err)
	}
	slog.Debug("remote artifact revision fetched", "host_id", hostID, "artifact_id", artifactID, "revision", revision, "bytes", len(data))
	return data, nil
}
