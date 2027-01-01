package orchestration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/aiguy110/tandem/internal/store"
)

// A person other than the owner uses a pinned dashboard at the level the
// owner gave them, and through it only the collections the owner allowed.
// ReadDashboard and WriteDashboard are the owner's own, unrestricted access.

// errDashboardCollection does not say whether the collection exists.
var errDashboardCollection = errors.New("this dashboard does not share that collection with you")

// ReadDashboardAs is ReadDashboard for a person other than the owner.
func (s *Service) ReadDashboardAs(ctx context.Context, person string, req DashboardRead) (any, error) {
	if err := s.checkDashboardLevel(req.Slug, person, false); err != nil {
		return nil, err
	}
	if req.Op == "view" {
		return s.ReadDashboard(ctx, req)
	}
	allowed, err := s.opts.Store.DashboardCollections(req.Slug)
	if err != nil {
		return nil, err
	}
	owner := req.Slug
	if req.Paddler != "" {
		row, err := s.opts.Store.PaddlerByRef(req.Paddler)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, errDashboardCollection
		}
		owner = row.Slug
		req.Paddler = owner
	}
	if req.Op != "list" && !allowed[store.DashboardCollection{Owner: owner, Collection: req.Collection}] {
		slog.Info("dashboard read refused", "paddler", req.Slug, "person", person, "op", req.Op, "owner", owner, "collection", req.Collection)
		return nil, errDashboardCollection
	}
	out, err := s.ReadDashboard(ctx, req)
	if err != nil || req.Op != "list" {
		return out, err
	}
	collections, ok := out.(map[string]any)["collections"].([]store.CollectionSummary)
	if !ok {
		return nil, errors.New("unexpected collection list")
	}
	return map[string]any{"collections": slices.DeleteFunc(collections, func(c store.CollectionSummary) bool {
		return !allowed[store.DashboardCollection{Owner: owner, Collection: c.Name}]
	})}, nil
}

// WriteDashboardAs is WriteDashboard for a person other than the owner.
func (s *Service) WriteDashboardAs(ctx context.Context, person string, req DashboardWrite) (any, error) {
	if err := s.checkDashboardLevel(req.Slug, person, true); err != nil {
		return nil, err
	}
	allowed, err := s.opts.Store.DashboardCollections(req.Slug)
	if err != nil {
		return nil, err
	}
	log := slog.With("paddler", req.Slug, "person", person, "op", req.Op, "collection", req.Collection, "doc_id", req.ID)
	if !allowed[store.DashboardCollection{Owner: req.Slug, Collection: req.Collection}] {
		log.Info("dashboard write by a person refused", "reason", "collection not allowed")
		return nil, errDashboardCollection
	}
	out, err := s.WriteDashboard(ctx, req)
	if err == nil {
		log.Info("dashboard write by a person")
	}
	return out, err
}

func (s *Service) checkDashboardLevel(slug, person string, edit bool) error {
	level, err := s.opts.Store.DashboardLevel(slug, person)
	if err != nil {
		return err
	}
	if level == store.DashboardEdit || level == store.DashboardView && !edit {
		return nil
	}
	slog.Info("dashboard access refused", "paddler", slug, "person", person, "level", level, "edit", edit)
	if level == "" {
		return errors.New("you have no access to this dashboard")
	}
	return errors.New("you can view this dashboard but not change it")
}

// DashboardAccessRequest is one dashboard access action from Paddler Details.
type DashboardAccessRequest struct {
	Action string // status, set_level or set_collection
	Slug   string
	Person string // set_level
	Level  string // set_level: view, edit or none
	// set_collection: a collection of Paddler (default: Slug) and whether the
	// dashboard may use it for people other than the owner.
	Paddler    string
	Collection string
	Allowed    bool
}

// DashboardAccess is who may use a dashboard besides the owner, and with
// which collections.
type DashboardAccess struct {
	// Levels maps handles to view or edit; others have no access.
	Levels map[string]string `json:"levels" ts:"Record<string, 'view' | 'edit'>"`
	// Collections are the ones the dashboard can use at all: the paddler's
	// own and the ones other paddlers share, plus any allowed earlier.
	Collections []DashboardAccessCollection `json:"collections" ts:"nonnull"`
}

type DashboardAccessCollection struct {
	Paddler string `json:"paddler"`
	Name    string `json:"name"`
	Allowed bool   `json:"allowed"`
}

// DashboardAccess runs one access action and returns the resulting access.
func (s *Service) DashboardAccess(req DashboardAccessRequest) (DashboardAccess, error) {
	var out DashboardAccess
	row, err := s.opts.Store.Paddler(req.Slug)
	if err != nil {
		return out, err
	}
	if row == nil || row.Status == "archived" {
		return out, fmt.Errorf("no paddler %q on this host", req.Slug)
	}
	switch req.Action {
	case "status":
	case "set_level":
		level := req.Level
		switch level {
		case store.DashboardView, store.DashboardEdit:
		case "none":
			level = ""
		default:
			return out, errors.New("a dashboard level is none, view or edit")
		}
		if err := s.opts.Store.SetDashboardLevel(req.Slug, req.Person, level); err != nil {
			return out, err
		}
		slog.Info("dashboard level set", "paddler", req.Slug, "person", req.Person, "level", req.Level)
		s.dashboardChanged()
	case "set_collection":
		if !collectionNameRE.MatchString(req.Collection) {
			return out, errors.New("a collection name is required")
		}
		c := store.DashboardCollection{Owner: cmp.Or(req.Paddler, req.Slug), Collection: req.Collection}
		if req.Allowed {
			if owner, err := s.opts.Store.Paddler(c.Owner); err != nil {
				return out, err
			} else if owner == nil {
				return out, fmt.Errorf("no paddler %q on this host", c.Owner)
			}
		}
		if err := s.opts.Store.SetDashboardCollection(req.Slug, c, req.Allowed); err != nil {
			return out, err
		}
		slog.Info("dashboard collection set", "paddler", req.Slug, "owner", c.Owner, "collection", c.Collection, "allowed", req.Allowed)
		s.dashboardChanged()
	default:
		return out, fmt.Errorf("unknown dashboard access action %q", req.Action)
	}
	return s.dashboardAccess(req.Slug)
}

func (s *Service) dashboardAccess(slug string) (DashboardAccess, error) {
	out := DashboardAccess{Collections: []DashboardAccessCollection{}}
	var err error
	if out.Levels, err = s.opts.Store.DashboardLevels(slug); err != nil {
		return out, err
	}
	allowed, err := s.opts.Store.DashboardCollections(slug)
	if err != nil {
		return out, err
	}
	paddlers, err := s.opts.Store.Paddlers()
	if err != nil {
		return out, err
	}
	for _, p := range paddlers {
		collections, err := s.opts.Store.Collections(p.Slug)
		if err != nil {
			return out, err
		}
		for _, c := range collections {
			key := store.DashboardCollection{Owner: p.Slug, Collection: c.Name}
			if p.Slug == slug || !c.Private && p.Status != "archived" || allowed[key] {
				out.Collections = append(out.Collections, DashboardAccessCollection{Paddler: p.Slug, Name: c.Name, Allowed: allowed[key]})
				delete(allowed, key)
			}
		}
	}
	// Allowed collections that are empty now can fill up again.
	for c := range allowed {
		out.Collections = append(out.Collections, DashboardAccessCollection{Paddler: c.Owner, Name: c.Collection, Allowed: true})
	}
	slices.SortFunc(out.Collections, func(a, b DashboardAccessCollection) int {
		if own := a.Paddler == slug; own != (b.Paddler == slug) {
			if own {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Paddler, b.Paddler), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}
