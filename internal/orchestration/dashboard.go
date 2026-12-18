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

// DashboardArtifacts resolves the current revision without reading its HTML.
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
	row, err := s.opts.Store.Paddler(req.Slug)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Status == "archived" || row.DashboardArtifactID == "" {
		return nil, errors.New("no pinned dashboard for this paddler")
	}
	if op != "" && (req.ArtifactID != row.DashboardArtifactID || req.Revision == "") {
		return nil, errors.New("dashboard pin changed; reopen it to read collections")
	}
	if s.opts.Artifacts == nil {
		return nil, artifacts.ErrUnavailable
	}
	rev, err := s.opts.Artifacts.Latest(ctx, row.DashboardArtifactID)
	if err != nil {
		return nil, err
	}
	owns, err := s.ownsDashboard(row, rev.PaddlerOwner)
	if err != nil {
		return nil, err
	}
	if !owns {
		return nil, errors.New("pinned artifact is not owned by this paddler")
	}
	if op == "" {
		return rev, nil
	}
	if req.Revision != rev.Revision {
		return nil, errors.New("dashboard revision changed; reopen it to read collections")
	}
	args := toolRequest{Paddler: req.Paddler, Collection: req.Collection, ID: req.ID, Where: req.Where, OrderBy: req.OrderBy, Cursor: req.Cursor}
	if req.Limit != 0 {
		args.Limit = &req.Limit
	}
	return s.collectionAs(op, args, row.Slug, nil)
}
