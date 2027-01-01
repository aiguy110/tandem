package automation

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	storepkg "github.com/aiguy110/tandem/internal/store"
)

// ShippedScript is a script that comes with Tandem, as an update of the home
// base left it.
type ShippedScript struct {
	// Root is the home base's checkout, Path the script's path in it.
	Root, Path string
	Version    string
	// Updated means the version Tandem ships was just merged into the file.
	Updated bool
	// IsShipped reports whether a source is one Tandem shipped, unchanged.
	IsShipped func(source []byte) bool
}

// shippedApproval starts the approval ID of a version that Tandem approved
// itself.
const shippedApproval = "shipped:"

type shippedKey struct{ repositoryID, path string }

func (s *Service) isShipped(repositoryID, path string) bool {
	_, ok := s.shipped.Load(shippedKey{repositoryID, path})
	return ok
}

// InstallShipped registers a shipped script and turns it on. It stays off if
// the user unregistered it, or changed it before any version was approved. One
// that the user never customized moves on to the shipped version by itself,
// unless that asks for more than the approved one. Any other update waits for
// their review while the approved version keeps running.
func (s *Service) InstallShipped(ctx context.Context, script ShippedScript) error {
	repo, err := resolveRepository(ctx, script.Root)
	if err != nil {
		return err
	}
	s.shipped.Store(shippedKey{repo.ID, script.Path}, true)
	log := slog.With("repository", repo.ID, "script", script.Path, "version", script.Version)
	versions, err := s.scriptVersions(repo, script.Path)
	if isMissingScript(err) {
		log.Info("shipped script was deleted from the home base; leaving it out")
		return nil
	}
	if err != nil {
		return err
	}
	job, err := s.jobForScript(repo.ID, script.Path)
	if err != nil {
		return err
	}
	if versions.approved == nil && versions.fileErr == nil && (job == nil || job.PausedBy != PausedByUser) && script.IsShipped(versions.file.Source) {
		proposal, err := versions.proposal()
		if err != nil {
			return err
		}
		// Registered first: if this is cut short, the next start gets here
		// again instead of taking the script for one the user unregistered.
		saved, err := s.registerJob(repo, versions.file)
		if err != nil {
			return err
		}
		log.Info("shipped script turned on", "job_id", saved.ID)
		return s.approveSource(repo, proposal, shippedApproval+script.Version)
	}
	if job == nil || (versions.approved == nil && job.PausedBy == PausedBySetup) {
		listed := versions.file
		if versions.approved != nil {
			listed = versions.approvedScript
		}
		if versions.fileErr != nil && versions.approved == nil {
			return versions.fileErr
		}
		saved, err := s.saveJob(repo, listed, PausedBySetup)
		if err == nil {
			log.Info("shipped script listed; it is off until the user turns it on", "job_id", saved.ID)
		}
		return err
	}
	if versions.approved != nil && versions.changed() && versions.fileErr == nil && script.IsShipped(versions.file.Source) && script.IsShipped(versions.approved.Source) {
		missing, err := s.missingGrants(repo, versions.file)
		if err != nil {
			return err
		}
		if len(missing) == 0 && registeredSpecHash(versions.file.Manifest) == job.ManifestHash {
			proposal, err := versions.proposal()
			if err != nil {
				return err
			}
			return s.approveSource(repo, proposal, shippedApproval+script.Version)
		}
		log.Info("shipped script's new version needs the user's approval", "missing_tools", len(missing))
	}
	if !job.Enabled {
		return nil
	}
	if script.Updated && versions.changed() {
		s.alert(JobAlert{Kind: JobAlertUpdate, Job: *job, Key: script.Version, Detail: fmt.Sprintf(
			"Tandem %s changes this script. The update is in the script file, merged with any changes you made; the version you approved runs until you review and approve it.", script.Version)})
	}
	return nil
}

// ShippedInUse reports whether a shipped script is on.
func (s *Service) ShippedInUse(ctx context.Context, root, path string) (bool, error) {
	repo, err := resolveRepository(ctx, root)
	if err != nil {
		return false, err
	}
	job, err := s.jobForScript(repo.ID, path)
	return job != nil && job.Enabled, err
}

// UserScriptsInUse reports whether the user has scripts of their own, or
// customized shipped ones, that are on or ran lately.
func (s *Service) UserScriptsInUse() (bool, error) {
	scripts, err := s.Store.ScriptsInUse()
	if err != nil {
		return false, err
	}
	for _, script := range scripts {
		if !s.isShipped(script.RepositoryID, script.ScriptPath) {
			return true, nil
		}
		approved, err := s.Store.AutomationApprovedSource(script.RepositoryID, script.ScriptPath)
		if err != nil {
			return false, err
		}
		if approved != nil && !strings.HasPrefix(approved.ApprovalID, shippedApproval) {
			return true, nil
		}
	}
	return false, nil
}

// checkApproved refuses to turn on a script no version of which may run yet.
func (s *Service) checkApproved(job storepkg.AutomationJob) error {
	if _, _, err := s.loadJobScript(job); err != nil {
		return fmt.Errorf("review the script before turning it on: %w", err)
	}
	return nil
}
