package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	tandem "github.com/aiguy110/tandem"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/homebase"
	"github.com/aiguy110/tandem/internal/setup"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/updater"
)

// UpgradeFindings is what this version, installed but not running yet, would
// have reviewed. The home base stays as it is, except that its shipped branch
// gets this version's scripts for the reviewing agent to merge.
func UpgradeFindings(ctx context.Context, home string) (updater.Findings, error) {
	var conflicts map[string]string
	files, err := homebase.ShippedScripts()
	if err == nil {
		var names []string
		names, err = homebase.ShippedConflicts(ctx, filepath.Join(home, "home-base"), buildinfo.Version, files)
		conflicts = hashes(files, names)
	}
	if err != nil {
		slog.Warn("shipped scripts not checked for conflicts", "error", err)
	}
	return upgradeFindings(home, conflicts)
}

// upgradeFindings is what of this version the user has not settled yet, given
// the shipped scripts that conflict with their changes.
func upgradeFindings(home string, conflicts map[string]string) (updater.Findings, error) {
	needsConfig, err := setup.ConfigNeedsReview(home)
	if err != nil {
		return updater.Findings{}, err
	}
	notes, err := updater.LoadNotes(tandem.ReleaseNotes)
	if err != nil {
		return updater.Findings{}, err
	}
	return updater.Unsettled(home, updater.Findings{Configuration: needsConfig, ConfigVersion: config.CurrentConfigVersion, Scripts: conflicts}, notes)
}

func hashes(files map[string][]byte, names []string) map[string]string {
	out := make(map[string]string, len(names))
	for _, name := range names {
		sum := sha256.Sum256(files[name])
		out[name] = hex.EncodeToString(sum[:])
	}
	return out
}

// areaInUse reports whether the user set up something in an area that release
// notes can affect. What Tandem sets up by itself does not count.
func areaInUse(home string, db *store.Store, scripts *automation.Service, area updater.Area) (bool, error) {
	switch area {
	case updater.AreaScripts:
		return scripts.UserScriptsInUse()
	case updater.AreaPaddlers:
		paddlers, err := db.Paddlers()
		for _, one := range paddlers {
			if one.Status != "archived" {
				return true, nil
			}
		}
		return false, err
	default:
		_, err := os.Stat(config.ConfigFilePath(home))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return true, err
	}
}
