package automation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
	storepkg "github.com/aiguy110/tandem/internal/store"
)

// A script that declares `approval: source` runs only in a version the user
// approved. The approved version is stored, so it keeps running while the file
// holds a change nobody has decided on. This is a review step for what agents
// change, not a sandbox: scripts are trusted host programs.

// ApprovalSource is the manifest approval value asking for it.
const ApprovalSource = "source"

var (
	// errSourceUnapproved: no version of the script was ever approved.
	errSourceUnapproved = errors.New("no version of this script is approved yet; propose it from a session with scripts_preapprove")
	errSourceMoved      = errors.New("another version of the script was approved in the meantime; propose the change again to compare it with that one")
)

func sourceHash(source []byte) string {
	sum := sha256.Sum256(source)
	return hex.EncodeToString(sum[:])
}

// scriptVersions is a script's file next to its approved version.
type scriptVersions struct {
	file Script
	// fileErr says why the file does not parse. It is still a change to an
	// approved script.
	fileErr error
	// approved and approvedScript are nil and zero before any approval.
	approved       *storepkg.AutomationApprovedSource
	approvedScript Script
	// shipped scripts are always pinned.
	shipped bool
}

// scriptVersions reads both versions. It fails when the file is missing, or
// does not parse and no approved version stands in for it.
func (s *Service) scriptVersions(repo repository, path string) (scriptVersions, error) {
	var v scriptVersions
	v.file, v.fileErr = LoadScript(repo.Root, path)
	if v.file.Path == "" {
		return v, v.fileErr
	}
	v.shipped = s.isShipped(repo.ID, v.file.Path)
	var err error
	if v.approved, err = s.Store.AutomationApprovedSource(repo.ID, v.file.Path); err != nil {
		return v, err
	}
	if v.approved != nil {
		manifest, err := ParseManifest(v.approved.Source)
		if err != nil {
			return v, fmt.Errorf("approved version of %s: %w", v.file.Path, err)
		}
		v.approvedScript = Script{Path: v.file.Path, FullPath: v.file.FullPath, Source: v.approved.Source, Manifest: manifest, Approved: true}
	}
	if v.fileErr != nil && !v.pinned() {
		return v, v.fileErr
	}
	return v, nil
}

// pinned reports whether only an approved version may run. Dropping the
// declaration is itself a change to approve: the file is free once both it and
// the approved version no longer have it. A script that comes with Tandem is
// never free, since updates change its file.
func (v scriptVersions) pinned() bool {
	return v.shipped || v.approvedScript.Manifest.Approval == ApprovalSource || v.file.Manifest.Approval == ApprovalSource
}

// changed reports whether the file holds a version the user must approve.
func (v scriptVersions) changed() bool {
	return v.pinned() && (v.approved == nil || v.approved.SourceHash != sourceHash(v.file.Source))
}

// runnable is the version Tandem runs on its own.
func (v scriptVersions) runnable() (Script, error) {
	switch {
	case !v.pinned():
		return v.file, nil
	case v.approved == nil:
		return Script{}, fmt.Errorf("%s: %w", v.file.Path, errSourceUnapproved)
	}
	return v.approvedScript, nil
}

// runnableScript loads the version of a script that scheduled, event and
// trigger runs use.
func (s *Service) runnableScript(repo repository, path string) (Script, error) {
	v, err := s.scriptVersions(repo, path)
	if err != nil {
		return Script{}, err
	}
	return v.runnable()
}

// sourceProposal is a new version of a script for the user to approve.
type sourceProposal struct {
	script  Script
	base    *storepkg.AutomationApprovedSource
	shipped bool
}

// proposal returns the file's version if the user has to approve it, else nil.
func (v scriptVersions) proposal() (*sourceProposal, error) {
	if !v.changed() {
		return nil, nil
	}
	if v.fileErr != nil {
		return nil, v.fileErr
	}
	if name := localImport(v.file.Source); name != "" {
		return nil, fmt.Errorf("%s declares approval: source but imports %q: the user approves this file alone, so it must hold all of the script's own code (packages are fine)", v.file.Path, name)
	}
	return &sourceProposal{script: v.file, base: v.approved, shipped: v.shipped}, nil
}

var localImportPattern = regexp.MustCompile("(?:\\bfrom|\\b(?:import|require)\\s*\\(?)\\s*[\"'`]((?:\\.{1,2}(?:/|[\"'`])|/|file:)[^\"'`\\n]*)")

// localImport names a file the source imports by path, "" for none. A path
// computed at run time is not seen.
func localImport(source []byte) string {
	match := localImportPattern.FindSubmatch(source)
	if match == nil {
		return ""
	}
	return strings.TrimRight(string(match[1]), "\"'`")
}

func (p *sourceProposal) baseHash() string {
	if p.base == nil {
		return ""
	}
	return p.base.SourceHash
}

// change is what the user reviews.
func (p *sourceProposal) change() *agentadapter.SourceChange {
	change := &agentadapter.SourceChange{Path: p.script.Path, New: string(p.script.Source)}
	if p.base != nil {
		change.Old = string(p.base.Source)
	}
	return change
}

// describe says what approving the version means.
func (p *sourceProposal) describe() string {
	var b strings.Builder
	if p.base == nil {
		b.WriteString("No version is approved yet, so it does not run on its own until you allow this one.")
	} else {
		b.WriteString("The version you approved before keeps running until you allow this one.")
	}
	if p.script.Manifest.Approval != ApprovalSource && !p.shipped {
		b.WriteString("\nThis version no longer asks for approval of its source: later edits will run without asking you.")
	}
	return b.String()
}

// approveSource stores the reviewed version, unless another one was approved
// since the review began.
func (s *Service) approveSource(repo repository, p *sourceProposal, approvalID string) error {
	hash := sourceHash(p.script.Source)
	log := slog.With("repository", repo.ID, "script", p.script.Path, "approval_id", approvalID, "source_hash", hash, "base_hash", p.baseHash())
	saved, err := s.Store.ApproveAutomationSource(storepkg.AutomationApprovedSource{RepositoryID: repo.ID, ScriptPath: p.script.Path,
		Source: p.script.Source, SourceHash: hash, ApprovalID: approvalID}, p.baseHash())
	if err != nil {
		log.Error("approved script source not stored", "error", err)
		return fmt.Errorf("store the approved source: %w", err)
	}
	if !saved {
		log.Warn("script source approval refused: another version was approved meanwhile")
		return errSourceMoved
	}
	log.Info("script source approved", "still_pinned", p.shipped || p.script.Manifest.Approval == ApprovalSource)
	if p.shipped {
		if job, err := s.jobForScript(repo.ID, p.script.Path); err != nil {
			log.Warn("update alert of an approved script not cleared", "error", err)
		} else if job != nil {
			s.clearAlerts(job.ID, JobAlertUpdate)
		}
	}
	return nil
}

// SourceReview is a script version waiting for the user, with all that
// approving it allows. Token names exactly this; SyncJob takes it back as proof
// of what was reviewed.
type SourceReview struct {
	agentadapter.SourceChange
	// Tools are the ones the version needs that have no grant yet.
	Tools []ToolPermission `json:"tools,omitempty"`
	// Events describes the events that will run it, if they are not the
	// approved ones.
	Events []string `json:"events,omitempty"`
	Token  string   `json:"token"`
}

func (s *Service) sourceReview(repo repository, p *sourceProposal) (*SourceReview, error) {
	missing, err := s.missingGrants(repo, p.script)
	if err != nil {
		return nil, err
	}
	// A shipped script that was never approved is registered all the same.
	var events []orchestration.Match
	if p.base == nil {
		_, events, err = registeredEvents(p.script.Manifest)
	} else {
		events, err = s.unapprovedEvents(repo, p.script)
	}
	if err != nil {
		return nil, err
	}
	review := &SourceReview{SourceChange: *p.change(), Tools: missing}
	owner := orchestration.SubscriptionOwner(p.script.Manifest.wakeProfile())
	for _, match := range events {
		review.Events = append(review.Events, match.Describe(owner))
	}
	token := p.baseHash() + ":" + sourceHash(p.script.Source)
	for _, tool := range missing {
		token += ":" + tool.Name
	}
	review.Token = sourceHash([]byte(token))
	return review, nil
}
