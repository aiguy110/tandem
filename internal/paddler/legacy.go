package paddler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/aiguy110/tandem/internal/store"
)

// Before v0.47.0 paddlers were called identities, and their homes lived at
// <parent>/identities/<slug>/identity.md.
const (
	legacyHomesDir = "identities"
	legacyFile     = "identity.md"
)

// MigrateLegacyHomes moves every registered home still at its pre-v0.47.0
// path to <parent>/paddlers/<slug>/paddler.md, commits the move in the home's
// repository, and records the new path. A home that cannot be moved is logged
// and keeps its old path, where its files are not found until moved by hand.
func (s *Service) MigrateLegacyHomes(ctx context.Context) {
	rows, err := s.opts.Store.Paddlers()
	if err != nil {
		slog.Error("listing paddlers for legacy home migration failed", "error", err)
		return
	}
	for _, row := range rows {
		if filepath.Base(filepath.Dir(row.Home)) != legacyHomesDir {
			continue
		}
		if err := s.migrateLegacyHome(ctx, row); err != nil {
			slog.Error("migrating legacy paddler home failed", "paddler", row.Slug, "home", row.Home, "error", err)
		}
	}
}

func (s *Service) migrateLegacyHome(ctx context.Context, row store.Paddler) error {
	defer s.gate(row.Slug)()
	old := s.recordedHome(row)
	h := home{slug: row.Slug, dir: filepath.Join(filepath.Dir(filepath.Dir(old.dir)), "paddlers", row.Slug), repo: old.repo}
	unlock := h.lock()
	defer unlock()
	switch _, err := os.Lstat(old.dir); {
	case err == nil:
		if _, err := os.Lstat(h.dir); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("both %s and %s exist", old.dir, h.dir)
		}
		if err := os.MkdirAll(filepath.Dir(h.dir), 0o755); err != nil {
			return err
		}
		if _, err := git(ctx, h.repo, "mv", h.rel(old.dir), h.rel(h.dir)); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(h.dir, legacyFile)); err == nil {
			if _, err := git(ctx, h.repo, "mv", h.rel(filepath.Join(h.dir, legacyFile)), h.rel(filepath.Join(h.dir, paddlerFile))); err != nil {
				return err
			}
		}
		// The files have moved; record the new path even if the commit fails.
		if err := h.commit(ctx, "rename from identity", "user", "", h.rel(old.dir), h.rel(h.dir)); err != nil {
			slog.Error("committing legacy paddler home move failed", "paddler", row.Slug, "repo", h.repo, "error", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	row.Home = h.dir
	if err := s.opts.Store.UpsertPaddler(row, store.PaddlerAudit{Slug: row.Slug, Actor: "user", Action: "move", Detail: h.dir}); err != nil {
		return err
	}
	slog.Info("migrated legacy paddler home", "paddler", row.Slug, "from", old.dir, "to", h.dir)
	return nil
}
