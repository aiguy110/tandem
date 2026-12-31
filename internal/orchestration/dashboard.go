package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/store"
)

// DashboardArtifacts resolves the current revision without reading its document.
type DashboardArtifacts interface {
	Latest(context.Context, string) (artifacts.Revision, error)
}

func (s *Service) dashboardChanged() {
	if s.opts.DashboardChanged != nil {
		s.opts.DashboardChanged()
	}
}

func (s *Service) ownsDashboard(row *store.Paddler, key string) (bool, error) {
	slug, createdAt, ok := strings.Cut(key, ":")
	if !ok || createdAt != strconv.FormatInt(row.CreatedAt, 10) {
		return false, nil
	}
	if slug == row.Slug {
		return true, nil
	}
	former, err := s.opts.Store.FormerPaddlerSlugs(row.Slug)
	return slices.Contains(former, slug), err
}

func (s *Service) setDashboard(ctx context.Context, req toolRequest) (any, error) {
	if req.ArtifactID == nil {
		return nil, errors.New("dashboard_set needs artifactId (empty to unpin)")
	}
	owner, _, err := s.collectionOwner(req.SessionID)
	if err != nil {
		return nil, err
	}
	row, err := s.opts.Store.Paddler(owner)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Status == "archived" {
		return nil, errors.New("dashboard owner is not registered or is archived")
	}
	id := *req.ArtifactID
	if id != "" {
		if s.opts.Artifacts == nil {
			return nil, artifacts.ErrUnavailable
		}
		rev, err := s.opts.Artifacts.Latest(ctx, id)
		if err != nil {
			return nil, err
		}
		owns, err := s.ownsDashboard(row, rev.PaddlerOwner)
		if err != nil {
			return nil, err
		}
		if !owns {
			return nil, errors.New("only an artifact published by your own paddler can be pinned; publish a new artifact to pin it")
		}
		// An artifact keeps its type, so the pin needs no later check.
		if rev.Type != artifacts.TypeHTML {
			return nil, errors.New("only an HTML artifact can be pinned as a dashboard")
		}
	}
	if err := s.opts.Store.SetPaddlerDashboard(owner, row.CreatedAt, id); err != nil {
		return nil, err
	}
	slog.Info("paddler dashboard pin set", "paddler", owner, "artifact_id", id, "caller", req.SessionID)
	if s.opts.DashboardPinChanged != nil {
		s.opts.DashboardPinChanged()
	}
	s.dashboardChanged()
	return map[string]string{"paddler": owner, "artifactId": id}, nil
}

// DashboardRead is a local browser request, not an agent-tool identity. The
// daemon derives the collection reader from the validated dashboard pin.
type DashboardRead struct {
	Op, Slug, ArtifactID, Revision string
	Paddler, Collection, ID        string
	OrderBy, Cursor                string
	Where                          json.RawMessage
	Limit                          int
}

// pinnedDashboard resolves slug's pinned dashboard revision, checking the
// artifact still belongs to that paddler.
func (s *Service) pinnedDashboard(ctx context.Context, slug string) (*store.Paddler, artifacts.Revision, error) {
	row, err := s.opts.Store.Paddler(slug)
	if err != nil {
		return nil, artifacts.Revision{}, err
	}
	if row == nil || row.Status == "archived" || row.DashboardArtifactID == "" {
		return nil, artifacts.Revision{}, errors.New("no pinned dashboard for this paddler")
	}
	if s.opts.Artifacts == nil {
		return nil, artifacts.Revision{}, artifacts.ErrUnavailable
	}
	rev, err := s.opts.Artifacts.Latest(ctx, row.DashboardArtifactID)
	if err != nil {
		return nil, artifacts.Revision{}, err
	}
	owns, err := s.ownsDashboard(row, rev.PaddlerOwner)
	if err != nil {
		return nil, artifacts.Revision{}, err
	}
	if !owns {
		return nil, artifacts.Revision{}, errors.New("pinned artifact is not owned by this paddler")
	}
	return row, rev, nil
}

// CheckDashboardPin reports whether artifactID at revision is still slug's
// pinned dashboard: the bridge acts only for the document the user opened.
func (s *Service) CheckDashboardPin(ctx context.Context, slug, artifactID, revision string) error {
	_, rev, err := s.pinnedDashboard(ctx, slug)
	if err != nil {
		return err
	}
	if artifactID != rev.ArtifactID || revision == "" {
		return errors.New("dashboard pin changed; reopen it")
	}
	if revision != rev.Revision {
		return errors.New("dashboard revision changed; reopen it")
	}
	return nil
}

// DashboardWrite is a local browser request from a pinned dashboard to change
// one of its own paddler's collection documents. Op is put, patch or delete;
// the fields mirror collection_put, collection_patch and collection_delete.
type DashboardWrite struct {
	Op, Slug, ArtifactID, Revision string
	Collection, ID                 string
	Data, Merge                    json.RawMessage
	IfRevision                     *int64
}

// checkDashboardRequest resolves slug's pinned dashboard and checks the
// request names its current artifact revision.
func (s *Service) checkDashboardRequest(ctx context.Context, slug, artifactID, revision, verb string) (*store.Paddler, error) {
	row, rev, err := s.pinnedDashboard(ctx, slug)
	if err != nil {
		return nil, err
	}
	if artifactID != rev.ArtifactID || revision == "" {
		return nil, errors.New("dashboard pin changed; reopen it to " + verb + " collections")
	}
	if revision != rev.Revision {
		return nil, errors.New("dashboard revision changed; reopen it to " + verb + " collections")
	}
	return row, nil
}

// WriteDashboard changes a document in the dashboard paddler's own
// collections. Only the paddler's own collections are writable; the write
// publishes collection_changed like the agent tools do.
func (s *Service) WriteDashboard(ctx context.Context, req DashboardWrite) (any, error) {
	var op string
	switch req.Op {
	case "put":
		op = paddlermcp.ToolCollectionPut
	case "patch":
		op = paddlermcp.ToolCollectionPatch
	case "delete":
		op = paddlermcp.ToolCollectionDelete
	default:
		return nil, errors.New("dashboard write operation must be put, patch or delete")
	}
	row, err := s.checkDashboardRequest(ctx, req.Slug, req.ArtifactID, req.Revision, "change")
	if err != nil {
		return nil, err
	}
	args := toolRequest{SessionID: "dashboard:" + row.Slug, Collection: req.Collection, ID: req.ID, Data: req.Data, Merge: req.Merge, IfRevision: req.IfRevision}
	out, err := s.collectionAs(op, args, row.Slug, nil)
	if err != nil {
		slog.Info("dashboard write refused", "paddler", row.Slug, "op", req.Op, "collection", req.Collection, "doc_id", req.ID, "error", err)
	}
	return out, err
}

func (s *Service) ReadDashboard(ctx context.Context, req DashboardRead) (any, error) {
	var op string
	switch req.Op {
	case "view":
	case "list":
		op = paddlermcp.ToolCollectionList
	case "get":
		op = paddlermcp.ToolCollectionGet
	case "query":
		op = paddlermcp.ToolCollectionQuery
	default:
		return nil, errors.New("dashboard operation must be view, list, get or query")
	}
	if op == "" {
		_, rev, err := s.pinnedDashboard(ctx, req.Slug)
		if err != nil {
			return nil, err
		}
		return rev, nil
	}
	row, err := s.checkDashboardRequest(ctx, req.Slug, req.ArtifactID, req.Revision, "read")
	if err != nil {
		return nil, err
	}
	args := toolRequest{Paddler: req.Paddler, Collection: req.Collection, ID: req.ID, Where: req.Where, OrderBy: req.OrderBy, Cursor: req.Cursor}
	if req.Limit != 0 {
		args.Limit = &req.Limit
	}
	return s.collectionAs(op, args, row.Slug, nil)
}
