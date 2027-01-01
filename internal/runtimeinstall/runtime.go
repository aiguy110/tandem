// Package runtimeinstall lazily provisions the JavaScript ACP server packages
// Tandem launches per agent (and the Playwright MCP server), installing each
// with Bun on first spawn rather than eagerly at daemon boot.
package runtimeinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	tandem "github.com/aiguy110/tandem"
	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/bunruntime"
	"github.com/aiguy110/tandem/internal/config"
)

// pin describes one npm package Tandem installs into Config.RuntimeRoot on
// demand, and the file whose presence indicates it is already installed.
type pin struct {
	packageName string
	spec        string // install argument, e.g. "pkg@^1.2.3"
	dist        string // path relative to RuntimeRoot that must exist once installed
}

// agentPins maps an agent id (config.Agent key / SpawnSpec.agent) to the ACP
// server package Tandem installs for it. Agents absent from this map are
// unmanaged/custom launches; EnsureAgent is a no-op for them.
var agentPins = map[string]pin{
	"claude": {packageName: "@agentclientprotocol/claude-agent-acp", spec: "@agentclientprotocol/claude-agent-acp@^0.70.0", dist: filepath.Join("node_modules", "@agentclientprotocol", "claude-agent-acp", "dist", "index.js")},
	"codex":  {packageName: "@agentclientprotocol/codex-acp", spec: "@agentclientprotocol/codex-acp@^1.8.0", dist: filepath.Join("node_modules", "@agentclientprotocol", "codex-acp", "dist", "index.js")},
	// Oh My Pi is its own ACP server (`omp acp`), so the managed package is the
	// agent itself. It requires Bun, which is why Tandem's runtime is Bun.
	"omp": {packageName: "@oh-my-pi/pi-coding-agent", spec: "@oh-my-pi/pi-coding-agent@^19.4.9", dist: filepath.Join("node_modules", "@oh-my-pi", "pi-coding-agent", "dist", "cli.js")},
}

// playwrightPin is the Playwright MCP server Tandem installs alongside an
// agent's ACP package when browser MCP tools are enabled.
var playwrightPin = pin{spec: "@playwright/mcp@^0.0.78", dist: filepath.Join("node_modules", "@playwright", "mcp", "cli.js")}

// transformersPin is the transformers.js runtime the session-title sidecar
// (runtime/slugger/server.ts) loads its ONNX model with. Exact: the sidecar's
// output was validated against this version.
var transformersPin = pin{spec: "@huggingface/transformers@4.3.2", dist: filepath.Join("node_modules", "@huggingface", "transformers", "package.json")}

// SluggerScript is the sidecar entry point relative to RuntimeRoot.
var SluggerScript = filepath.Join("slugger", "server.ts")

// EmbedderScript is the embeddings sidecar entry point relative to RuntimeRoot.
var EmbedderScript = filepath.Join("embedder", "server.ts")

// OMPInferenceExtension is the omp extension, relative to RuntimeRoot, that
// lists the fleet's chat models in omp sessions (config.yml.example passes it
// to `omp acp` with -e).
var OMPInferenceExtension = filepath.Join("omp", "tandem-inference.ts")

// installMu serializes all installs into the shared RuntimeRoot node_modules;
// concurrent installs into the same node_modules can corrupt it.
var installMu installLock

const lockFileName = "agents.lock.json"

type LockedAgent struct {
	Package         string `json:"package"`
	Constraint      string `json:"constraint"`
	Version         string `json:"version"`
	Integrity       string `json:"integrity,omitempty"`
	Path            string `json:"path"`
	PreviousVersion string `json:"previousVersion,omitempty"`
	PreviousPath    string `json:"previousPath,omitempty"`
	// Fork is set when this distribution was installed from a tracked fork
	// rather than from the published package. See fork.go.
	Fork *LockedFork `json:"fork,omitempty"`
}
type Lockfile struct {
	Version int                    `json:"version"`
	Agents  map[string]LockedAgent `json:"agents"`
}

func ManagedAgents() map[string]LockedAgent {
	out := make(map[string]LockedAgent, len(agentPins))
	for id, p := range agentPins {
		out[id] = LockedAgent{Package: p.packageName, Constraint: strings.TrimPrefix(p.spec, p.packageName+"@")}
	}
	return out
}

func ReadLock(root string) (Lockfile, error) {
	l := Lockfile{Version: 1, Agents: map[string]LockedAgent{}}
	b, err := os.ReadFile(filepath.Join(root, lockFileName))
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return l, fmt.Errorf("read agent lockfile: %w", err)
	}
	if l.Agents == nil {
		l.Agents = map[string]LockedAgent{}
	}
	return l, nil
}

func writeLock(root string, l Lockfile) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(root, ".agents-lock-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(root, lockFileName))
}

// EnsureManaged installs (once) and pins a managed adapter for a newly-created
// session, or for an existing session the registry is moving onto the current
// build (an explicit harness restart, or an idle session's first start after a
// daemon restart).
func EnsureManaged(ctx context.Context, cfg config.Config, agent string, log io.Writer) (*agentadapter.Distribution, error) {
	p, ok := agentPins[agent]
	if !ok {
		return nil, nil
	}
	fork, forked, err := ForkFor(cfg, agent)
	if err != nil {
		return nil, err
	}
	if forked {
		return ensureFork(ctx, cfg, agent, fork, log)
	}
	installMu.Lock()
	defer installMu.Unlock()
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	locked, ok := l.Agents[agent]
	if !ok || !distExists(locked.Path, p.dist) {
		bun, err := resolveBun(ctx, cfg, log)
		if err != nil {
			return nil, err
		}
		// Pick the concrete version Tandem's compatibility range selects.
		constraint := strings.TrimPrefix(p.spec, p.packageName+"@")
		published, err := publishedVersions(ctx, p.packageName)
		if err != nil {
			return nil, err
		}
		version, found := newestInRange(published, constraint)
		if !found {
			return nil, fmt.Errorf("provision agent %s: no published %s satisfies %s", agent, p.packageName, constraint)
		}
		integrity := publishedIntegrity(ctx, p.packageName, version)
		slog.Info("provisioning managed ACP distribution", "agent", agent, "package", p.packageName, "version", version)
		root := filepath.Join(cfg.RuntimeRoot, "agents", agent, version)
		if !distExists(root, p.dist) {
			if err := ensureRuntimeRoot(root); err != nil {
				return nil, err
			}
			if err := installAt(ctx, cfg, bun, root, p.packageName+"@"+version, log); err != nil {
				return nil, err
			}
		}
		if !distExists(root, p.dist) {
			return nil, fmt.Errorf("provision agent %s: install completed without required ACP module %s", agent, p.dist)
		}
		locked = LockedAgent{Package: p.packageName, Constraint: strings.TrimPrefix(p.spec, p.packageName+"@"), Version: version, Integrity: integrity, Path: root}
		l.Agents[agent] = locked
		if err := writeLock(cfg.RuntimeRoot, l); err != nil {
			return nil, err
		}
	}
	return &agentadapter.Distribution{Source: "npm", Package: locked.Package, Version: locked.Version, Integrity: locked.Integrity, Path: locked.Path}, nil
}

// CurrentBuild is the managed distribution a new session of an agent would pin
// right now.
type CurrentBuild struct {
	Version string
	// Installed reports whether that build is already provisioned. False means
	// moving onto it first builds (a re-pinned fork) or installs it.
	Installed bool
}

// Outdated reports whether a session pinned to pinned would run a different
// build than a new session. A managed launch with no pin at all predates
// pinning and runs whatever the shared tree holds, so it counts as outdated.
func (c CurrentBuild) Outdated(pinned *agentadapter.Distribution) bool {
	return pinned == nil || pinned.Version != c.Version
}

// CurrentDistribution reports which build EnsureManaged would pin for agent
// right now, reading only config.yml's fork record and the lockfile: it never
// contacts the registry, builds, or installs, so it is cheap enough to run for
// every session summary. ok is false for an unmanaged agent, and for a
// published agent with no usable lockfile entry, whose version EnsureManaged
// would pick from the registry.
//
// It deliberately does not take installMu: an install holds it for the whole
// download, and the lockfile is replaced by atomic rename, so a lock-free read
// always sees a complete file.
func CurrentDistribution(cfg config.Config, agent string) (current CurrentBuild, ok bool, err error) {
	p, managed := agentPins[agent]
	if !managed {
		return CurrentBuild{}, false, nil
	}
	fork, forked, err := ForkFor(cfg, agent)
	if err != nil {
		return CurrentBuild{}, false, err
	}
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return CurrentBuild{}, false, err
	}
	locked := l.Agents[agent]
	if forked {
		// Mirrors ensureFork: the fork record, not the lockfile, decides.
		if forkLockCurrent(locked, fork, p.dist) {
			return CurrentBuild{Version: locked.Version, Installed: true}, true, nil
		}
		return CurrentBuild{Version: fork.DistributionVersion()}, true, nil
	}
	if locked.Version == "" || !distExists(locked.Path, p.dist) {
		return CurrentBuild{}, false, nil
	}
	return CurrentBuild{Version: locked.Version, Installed: true}, true, nil
}

func installAt(ctx context.Context, cfg config.Config, bun, root, spec string, log io.Writer) error {
	fmt.Fprintf(log, "tandem: installing managed ACP distribution %s in %s\n", spec, root)
	return bunAdd(ctx, cfg, bun, root, spec, log)
}

// bunAdd installs spec into the package at dir and records it (exactly) in
// that package.json, so a later install there does not prune it. Bun does not
// run dependencies' lifecycle scripts unless they are trusted; the packages
// Tandem manages ship prebuilt.
func bunAdd(ctx context.Context, cfg config.Config, bun, dir, spec string, log io.Writer) error {
	started := time.Now()
	cmd := exec.CommandContext(ctx, bun, "add", "--exact", spec)
	cmd.Dir = dir
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Env = buildEnv(cfg, bun)
	if err := cmd.Run(); err != nil {
		slog.Warn("bun add failed", "spec", spec, "dir", dir, "elapsed", time.Since(started), "error", err)
		return fmt.Errorf("provision %s with bun add: %w", spec, err)
	}
	slog.Info("bun add completed", "spec", spec, "dir", dir, "elapsed", time.Since(started))
	return nil
}

// ManagedLaunch reports whether an ACP launch's first argument is the managed
// package entry point for agent. An operator override that launches something
// else (a globally installed CLI, a custom script) must be left alone rather
// than having its first argument replaced by a pinned distribution.
func ManagedLaunch(agent string, args []string) bool {
	p, ok := agentPins[agent]
	return ok && len(args) > 0 && strings.HasSuffix(filepath.ToSlash(args[0]), "/"+filepath.ToSlash(p.dist))
}

// InstalledEntryPoint returns the ACP entry point of agent's distribution
// recorded in the lockfile, if it is installed. Unlike EnsureManaged it never
// installs, builds, or contacts a registry, so read-only callers (the resume
// catalog's session/list probe) can run the build sessions use.
func InstalledEntryPoint(cfg config.Config, agent string) (string, bool) {
	p, ok := agentPins[agent]
	if !ok {
		return "", false
	}
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return "", false
	}
	locked := l.Agents[agent]
	if locked.Path == "" || !distExists(locked.Path, p.dist) {
		return "", false
	}
	return filepath.Join(locked.Path, p.dist), true
}

func EntryPoint(agent string, d *agentadapter.Distribution) (string, bool) {
	p, ok := agentPins[agent]
	if !ok || d == nil {
		return "", false
	}
	return filepath.Join(d.Path, p.dist), true
}

// UpdateKind distinguishes the two things a newer upstream release can mean.
const (
	// UpdateKindRelease is a plain published upgrade: install it.
	UpdateKindRelease = "release"
	// UpdateKindRebase is a new upstream release for an agent whose ACP server
	// Tandem carries as a fork. It cannot be installed directly without losing
	// the fork's change, so it is offered as a rebase for an agent to perform.
	UpdateKindRebase = "rebase"
	// UpdateKindAdopt is a newer fork tree another instance published on the
	// fork branch (see blessed.go): re-pin to it instead of rebasing again.
	UpdateKindAdopt = "adopt"
	// UpdateKindRetire is a fork branch whose manifest says the fork is no
	// longer needed: return to the published package.
	UpdateKindRetire = "retire"
)

type UpdateInfo struct {
	Agent, Package, Constraint, CurrentVersion, LatestVersion string
	// Kind is one of the UpdateKind constants.
	Kind string
	// Fork carries the tracking record for the fork kinds, so the notification
	// and the rebase agent have the repo, ref and reason to hand.
	Fork *config.ACPFork
	// Blessed is the fork branch's published tree for UpdateKindAdopt and
	// UpdateKindRetire.
	Blessed *BlessedFork
}

// OfferKey identifies one offer, so dismissing it suppresses only that offer.
// A blessed tree can move at the same upstream version (a new carried PR), so
// its tip is part of the key.
func (u UpdateInfo) OfferKey() string {
	if u.Blessed != nil {
		return u.Kind + ":" + u.LatestVersion + "@" + u.Blessed.Commit
	}
	return u.LatestVersion
}

//ts:name ManagedAdapter
type AdapterStatus struct {
	Agent             string   `json:"agent"`
	Package           string   `json:"package"`
	Constraint        string   `json:"constraint"`
	CurrentVersion    string   `json:"currentVersion"`
	InstalledVersions []string `json:"installedVersions" ts:"nonnull"`
	// AvailableVersions is every published version, newest first — not only the
	// ones inside Constraint, which only seeds a fresh install.
	AvailableVersions []string `json:"availableVersions" ts:"nonnull"`
	// LatestVersion is the newest published *release*. AvailableVersions can lead
	// with a prerelease (1.12.1-preview.1 outranks 1.12.0 in semver), and an
	// "update to latest" action must never mean "move onto a preview", so this is
	// the version such an action should offer.
	LatestVersion string `json:"latestVersion,omitempty"`
	// Fork is set when this agent's ACP server is tracked as a fork. While it is
	// set, the published versions above are not what runs: they are what the
	// agent would return to once the fork is retired.
	Fork *ForkStatus `json:"fork,omitempty"`
}

func AdapterCatalog(ctx context.Context, cfg config.Config) ([]AdapterStatus, error) {
	installMu.Lock()
	defer installMu.Unlock()
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	forks, err := config.LoadACPForks(cfg.Home)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(agentPins))
	for id := range agentPins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]AdapterStatus, 0, len(ids))
	for _, agent := range ids {
		p := agentPins[agent]
		constraint := strings.TrimPrefix(p.spec, p.packageName+"@")
		versions, err := publishedVersions(ctx, p.packageName)
		if err != nil {
			return nil, fmt.Errorf("list %s versions: %w", agent, err)
		}
		locked := l.Agents[agent]
		current := locked.Version
		if current == "" {
			current, _ = installedVersion(cfg.RuntimeRoot, p)
		}
		installed := installedVersions(cfg.RuntimeRoot, agent, p)
		if current != "" && !slices.Contains(installed, current) {
			installed = append(installed, current)
			sortVersions(installed)
		}
		row := AdapterStatus{Agent: agent, Package: p.packageName, Constraint: constraint, CurrentVersion: current, InstalledVersions: installed, AvailableVersions: versions}
		if latest, ok := newestPublished(versions); ok {
			row.LatestVersion = latest
		}
		if fork, tracked := forks[agent]; tracked {
			status := &ForkStatus{
				Repo: fork.Repo, Ref: fork.Ref, Commit: fork.Commit, ShortCommit: fork.ShortCommit(),
				Clone:           config.ForkCloneDir(cfg.RuntimeRoot, agent, fork),
				UpstreamPackage: fork.UpstreamPackage, UpstreamRepo: fork.UpstreamRepo,
				UpstreamVersion: fork.UpstreamVersion, Reason: fork.Reason, UpstreamPRs: fork.UpstreamPRs,
				PackageDir: fork.PackageDir, BuildScript: fork.BuildScript, Follow: fork.Follow,
				Installed: forkLockCurrent(locked, fork, p.dist),
			}
			// Newest published release, so the UI can say whether the fork is
			// behind without a second round trip. Only set when it is actually
			// ahead of the fork's baseline.
			if newest, ok := newestPublished(versions); ok && semverNewer(newest, fork.UpstreamVersion) {
				status.LatestUpstreamVersion = newest
			}
			row.CurrentVersion = fork.DistributionVersion()
			row.Fork = status
		}
		out = append(out, row)
	}
	return out, nil
}

// installedVersions never returns nil: AdapterStatus serializes it, and the UI
// reads it as an array, so an agent with nothing installed must be `[]`, not
// `null`.
func installedVersions(root, agent string, p pin) []string {
	out := []string{}
	entries, err := os.ReadDir(filepath.Join(root, "agents", agent))
	if err != nil {
		return out
	}
	for _, entry := range entries {
		// Fork builds live beside published versions but are not points on the
		// published version line: offering one as a selectable version would
		// produce a choice InstallUpdate must then refuse. They are reported
		// through AdapterStatus.Fork instead.
		if entry.IsDir() && !config.IsForkVersion(entry.Name()) && distExists(filepath.Join(root, "agents", agent, entry.Name()), p.dist) {
			out = append(out, entry.Name())
		}
	}
	sortVersions(out)
	return out
}

// CheckUpdates looks for newer published versions of each managed ACP server.
// It never mutates the runtime.
//
// The offer is always the newest published release, regardless of the agent's
// declared constraint: that constraint only seeds a fresh install, and in
// practice ACP adapters have not broken across upstream releases, so a stale
// pin should never hold an update back.
func CheckUpdates(ctx context.Context, cfg config.Config) ([]UpdateInfo, error) {
	if os.Getenv("TANDEM_NO_UPDATE_CHECK") != "" {
		return nil, nil
	}
	out, err := checkPublished(ctx, cfg)
	if err != nil {
		return nil, err
	}
	forks, err := config.LoadACPForks(cfg.Home)
	if err != nil {
		return nil, err
	}
	// The fork branches are read outside installMu: they are network fetches
	// that must not hold up a session spawn's install.
	for agent, fork := range forks {
		if _, managed := agentPins[agent]; !managed || fork.Follow == config.ForkFollowOff {
			continue
		}
		b, err := ReadBlessed(ctx, cfg, agent, fork)
		if err != nil {
			// The branch is advisory; an unreachable one leaves the npm-based
			// rebase offer standing.
			slog.Warn("could not read blessed ACP fork branch", "agent", agent, "repo", fork.Repo, "ref", fork.Ref, "error", err)
			continue
		}
		kind := blessedOffer(fork, b)
		slog.Debug("checked blessed ACP fork branch", "agent", agent, "repo", fork.Repo, "ref", fork.Ref,
			"pinned", fork.Commit, "tip", b.Commit, "has_manifest", b.Manifest != nil, "offer", kind)
		if kind == "" {
			continue
		}
		record := fork
		record.Clone = config.ForkCloneDir(cfg.RuntimeRoot, agent, fork)
		latest := b.Manifest.UpstreamVersion
		if kind == UpdateKindRetire {
			latest = b.Manifest.RetiredFor
		}
		offer := UpdateInfo{Agent: agent, Package: fork.UpstreamPackage, CurrentVersion: fork.UpstreamVersion,
			LatestVersion: latest, Kind: kind, Fork: &record, Blessed: &b}
		// A blessed tree supersedes the rebase offer for the same agent: the
		// rebase may already be done, and if the tree is still behind npm the
		// rebase is offered again once it is adopted.
		out = slices.DeleteFunc(out, func(u UpdateInfo) bool { return u.Agent == agent })
		out = append(out, offer)
	}
	return out, nil
}

// checkPublished is CheckUpdates' npm half.
func checkPublished(ctx context.Context, cfg config.Config) ([]UpdateInfo, error) {
	installMu.Lock()
	defer installMu.Unlock()
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	forks, err := config.LoadACPForks(cfg.Home)
	if err != nil {
		return nil, err
	}
	var out []UpdateInfo
	for agent, p := range agentPins {
		// A fork-tracked agent is compared against the release its fork sits on,
		// not against the installed distribution: the installed version is a
		// fork build and is not a point on the published version line.
		constraint := strings.TrimPrefix(p.spec, p.packageName+"@")
		if fork, tracked := forks[agent]; tracked {
			// A fork-tracked agent is compared against the release its fork sits
			// on, not the installed distribution: the installed version is a fork
			// build and is not a point on the published version line.
			versions, err := publishedVersions(ctx, fork.UpstreamPackage)
			if err != nil {
				return nil, fmt.Errorf("check %s upstream release: %w", agent, err)
			}
			latest, ok := newestPublished(versions)
			if ok && semverNewer(latest, fork.UpstreamVersion) {
				record := fork
				// Resolve the default clone location so consumers (the rebase
				// notification's by-hand path) never see an empty directory.
				record.Clone = config.ForkCloneDir(cfg.RuntimeRoot, agent, fork)
				out = append(out, UpdateInfo{Agent: agent, Package: fork.UpstreamPackage, Constraint: constraint,
					CurrentVersion: fork.UpstreamVersion, LatestVersion: latest,
					Kind: UpdateKindRebase, Fork: &record})
			}
			continue
		}
		locked, ok := l.Agents[agent]
		if !ok || locked.Version == "" {
			if version, found := installedVersion(cfg.RuntimeRoot, p); found {
				locked = LockedAgent{Package: p.packageName, Constraint: constraint, Version: version, Path: cfg.RuntimeRoot}
			} else {
				continue
			}
		}
		versions, err := publishedVersions(ctx, p.packageName)
		if err != nil {
			return nil, fmt.Errorf("check %s update: %w", agent, err)
		}
		update, ok := pickUpdate(agent, p.packageName, constraint, locked.Version, versions)
		if ok {
			out = append(out, update)
		}
	}
	return out, nil
}

// RebaseOffer returns the npm rebase offer for one fork-tracked agent, when its
// fork sits behind the newest upstream release. CheckUpdates drops this offer
// when a blessed tree supersedes it, but the operator can still ask for a
// rebase agent explicitly from the adapter manager.
func RebaseOffer(ctx context.Context, cfg config.Config, agent string) (UpdateInfo, bool, error) {
	p, managed := agentPins[agent]
	if !managed {
		return UpdateInfo{}, false, nil
	}
	forks, err := config.LoadACPForks(cfg.Home)
	if err != nil {
		return UpdateInfo{}, false, err
	}
	fork, tracked := forks[agent]
	if !tracked {
		return UpdateInfo{}, false, nil
	}
	versions, err := publishedVersions(ctx, fork.UpstreamPackage)
	if err != nil {
		return UpdateInfo{}, false, fmt.Errorf("check %s upstream release: %w", agent, err)
	}
	latest, ok := newestPublished(versions)
	if !ok || !semverNewer(latest, fork.UpstreamVersion) {
		return UpdateInfo{}, false, nil
	}
	record := fork
	record.Clone = config.ForkCloneDir(cfg.RuntimeRoot, agent, fork)
	return UpdateInfo{Agent: agent, Package: fork.UpstreamPackage, Constraint: strings.TrimPrefix(p.spec, p.packageName+"@"),
		CurrentVersion: fork.UpstreamVersion, LatestVersion: latest, Kind: UpdateKindRebase, Fork: &record}, true, nil
}

// pickUpdate returns the offer to make for one agent's published version list:
// the newest release (never a prerelease), if it is newer than current.
func pickUpdate(agent, pkg, constraint, current string, versions []string) (UpdateInfo, bool) {
	newest, ok := newestPublished(versions)
	if !ok || !semverNewer(newest, current) {
		return UpdateInfo{}, false
	}
	return UpdateInfo{Agent: agent, Package: pkg, Constraint: constraint,
		CurrentVersion: current, LatestVersion: newest, Kind: UpdateKindRelease}, true
}

// InstallUpdate installs a selected published version beside all existing
// versions, then atomically changes the preferred resolution for new sessions.
func InstallUpdate(ctx context.Context, cfg config.Config, agent, version string, log io.Writer) (LockedAgent, error) {
	installMu.Lock()
	defer installMu.Unlock()
	p, ok := agentPins[agent]
	if !ok {
		return LockedAgent{}, fmt.Errorf("agent %s is not managed", agent)
	}
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return LockedAgent{}, err
	}
	current, ok := l.Agents[agent]
	// Installing a published version over a tracked fork would silently drop the
	// change the fork carries. Retiring a fork is a deliberate act with its own
	// entry point, so point the caller at it instead of guessing.
	if current.Fork != nil {
		forks, forkErr := config.LoadACPForks(cfg.Home)
		if forkErr != nil {
			return LockedAgent{}, forkErr
		}
		if _, tracked := forks[agent]; tracked {
			return LockedAgent{}, fmt.Errorf("agent %s tracks the ACP fork %s (%s); rebase it, or run 'tandem acp upstream %s' to return to the published package",
				agent, current.Fork.Repo, current.Fork.Ref, agent)
		}
	}
	if !ok {
		if installed, found := installedVersion(cfg.RuntimeRoot, p); found {
			current = LockedAgent{Package: p.packageName, Constraint: strings.TrimPrefix(p.spec, p.packageName+"@"), Version: installed, Path: cfg.RuntimeRoot}
		} else {
			return LockedAgent{}, fmt.Errorf("agent %s is not installed", agent)
		}
	}
	bun, err := resolveBun(ctx, cfg, log)
	if err != nil {
		return LockedAgent{}, err
	}
	published, err := publishedVersions(ctx, p.packageName)
	if err != nil {
		return LockedAgent{}, err
	}
	// The version must exist, but it need not be inside the declared constraint,
	// which only seeds a fresh install. Installing beside the current version and
	// leaving Rollback available keeps any version safe to try.
	if !slices.Contains(published, version) {
		return LockedAgent{}, fmt.Errorf("%s has no published version %s", p.packageName, version)
	}
	slog.Info("installing ACP adapter version", "agent", agent, "package", p.packageName,
		"version", version, "previous_version", current.Version)
	// Adopt a legacy shared-node_modules install into an immutable directory
	// before replacing it, so rollback and old session restoration cannot be
	// affected by a future mutation of the shared runtime.
	if current.Path == cfg.RuntimeRoot {
		oldRoot := filepath.Join(cfg.RuntimeRoot, "agents", agent, current.Version)
		if !distExists(oldRoot, p.dist) {
			if err := ensureRuntimeRoot(oldRoot); err != nil {
				return LockedAgent{}, err
			}
			if err := installAt(ctx, cfg, bun, oldRoot, p.packageName+"@"+current.Version, log); err != nil {
				return LockedAgent{}, err
			}
		}
		current.Path = oldRoot
	}
	root := filepath.Join(cfg.RuntimeRoot, "agents", agent, version)
	if !distExists(root, p.dist) {
		if err := ensureRuntimeRoot(root); err != nil {
			return LockedAgent{}, err
		}
		if err := installAt(ctx, cfg, bun, root, p.packageName+"@"+version, log); err != nil {
			return LockedAgent{}, err
		}
	}
	if !distExists(root, p.dist) {
		return LockedAgent{}, fmt.Errorf("update agent %s: required entry point is missing", agent)
	}
	integrity := publishedIntegrity(ctx, p.packageName, version)
	next := LockedAgent{Package: p.packageName, Constraint: strings.TrimPrefix(p.spec, p.packageName+"@"), Version: version, Integrity: integrity, Path: root, PreviousVersion: current.Version, PreviousPath: current.Path}
	l.Agents[agent] = next
	if err := writeLock(cfg.RuntimeRoot, l); err != nil {
		return LockedAgent{}, err
	}
	return next, nil
}

func installedVersion(root string, p pin) (string, bool) {
	packageDir := filepath.Dir(filepath.Dir(filepath.Join(root, p.dist)))
	// Scoped packages have one additional directory between node_modules and package.
	if strings.HasPrefix(p.packageName, "@") {
		packageDir = filepath.Dir(filepath.Dir(filepath.Join(root, p.dist)))
	}
	b, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return "", false
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(b, &manifest) != nil || manifest.Version == "" {
		return "", false
	}
	return manifest.Version, true
}

func Rollback(ctx context.Context, cfg config.Config, agent string) (LockedAgent, error) {
	installMu.Lock()
	defer installMu.Unlock()
	l, err := ReadLock(cfg.RuntimeRoot)
	if err != nil {
		return LockedAgent{}, err
	}
	current, ok := l.Agents[agent]
	if !ok || current.PreviousVersion == "" {
		return LockedAgent{}, fmt.Errorf("agent %s has no rollback version", agent)
	}
	p := agentPins[agent]
	if !distExists(current.PreviousPath, p.dist) {
		return LockedAgent{}, fmt.Errorf("rollback distribution %s is missing", current.PreviousVersion)
	}
	previous := LockedAgent{Package: current.Package, Constraint: current.Constraint, Version: current.PreviousVersion, Path: current.PreviousPath, PreviousVersion: current.Version, PreviousPath: current.Path}
	l.Agents[agent] = previous
	if err := writeLock(cfg.RuntimeRoot, l); err != nil {
		return LockedAgent{}, err
	}
	return previous, nil
}

// EnsureAgent installs the ACP server package (and, if enabled, the
// Playwright MCP server) that sessionID needs before it can be spawned. It is
// a no-op for agent ids not in agentPins (custom/unmanaged agents launch
// arbitrary commands Tandem does not provision). Safe to call concurrently
// and repeatedly; installs are serialized and skipped once already present.
func EnsureAgent(ctx context.Context, cfg config.Config, sessionID string, log io.Writer) error {
	p, ok := agentPins[sessionID]
	if !ok {
		return nil
	}
	if ready(cfg, p) {
		return nil
	}

	installMu.Lock()
	defer installMu.Unlock()

	// Re-check now that we hold the lock: another goroutine may have just
	// finished installing this same agent's package.
	if ready(cfg, p) {
		return nil
	}

	bun, err := resolveBun(ctx, cfg, log)
	if err != nil {
		return err
	}
	if err := ensureRuntimeRoot(cfg.RuntimeRoot); err != nil {
		return err
	}

	if !distExists(cfg.RuntimeRoot, p.dist) {
		if err := install(ctx, cfg, bun, p.spec, log); err != nil {
			return err
		}
		if !distExists(cfg.RuntimeRoot, p.dist) {
			return fmt.Errorf("provision agent %s: install completed without required ACP module %s", sessionID, p.dist)
		}
	}
	return ensureBrowserMCP(ctx, cfg, bun, log)
}

// EnsureRuntime makes the JS runtime every ACP launch, browser MCP, importer
// and automation script runs on available, and installs the Playwright MCP
// server when browser tools are enabled. Spawns call it even when the agent's
// own distribution is already pinned, because the pinned distribution says
// nothing about whether the runtime or the shared browser server is present.
func EnsureRuntime(ctx context.Context, cfg config.Config, log io.Writer) error {
	if cfg.Bun.Managed {
		if err := bunruntime.Ensure(ctx, cfg.Bun.Root, cfg.Bun.Version, log); err != nil {
			return fmt.Errorf("provision managed bun: %w", err)
		}
	}
	if err := stageFile(filepath.Join(cfg.RuntimeRoot, OMPInferenceExtension), tandem.RuntimeOMPInferenceExtension, 0o644); err != nil {
		return fmt.Errorf("stage %s: %w", OMPInferenceExtension, err)
	}
	if !cfg.Browser.MCPEnabled || distExists(cfg.RuntimeRoot, playwrightPin.dist) {
		return nil
	}
	installMu.Lock()
	defer installMu.Unlock()
	bun, err := resolveBun(ctx, cfg, log)
	if err != nil {
		return err
	}
	if err := ensureRuntimeRoot(cfg.RuntimeRoot); err != nil {
		return err
	}
	return ensureBrowserMCP(ctx, cfg, bun, log)
}

// ensureBrowserMCP installs the shared Playwright MCP server when browser tools
// are enabled and it is missing. Callers must hold installMu.
func ensureBrowserMCP(ctx context.Context, cfg config.Config, bun string, log io.Writer) error {
	if !cfg.Browser.MCPEnabled || distExists(cfg.RuntimeRoot, playwrightPin.dist) {
		return nil
	}
	if err := install(ctx, cfg, bun, playwrightPin.spec, log); err != nil {
		return err
	}
	if !distExists(cfg.RuntimeRoot, playwrightPin.dist) {
		return fmt.Errorf("provision playwright mcp: install completed without required module")
	}
	return nil
}

// EnsureHistory provisions the runtime and the embedded, version-matched
// SDK/runner used by historyimport.Runner. Bun executes the TypeScript directly,
// so no transpiler package is needed. It is explicit rather than daemon-startup
// work; lifecycle callers decide when an importer scan should incur
// provisioning.
func EnsureHistory(ctx context.Context, cfg config.Config, log io.Writer) error {
	installMu.Lock()
	defer installMu.Unlock()

	if cfg.Bun.Managed {
		if err := bunruntime.Ensure(ctx, cfg.Bun.Root, cfg.Bun.Version, log); err != nil {
			return fmt.Errorf("provision managed bun: %w", err)
		}
	}
	if err := ensureRuntimeRoot(cfg.RuntimeRoot); err != nil {
		return err
	}
	files := map[string][]byte{
		filepath.Join("history", "sdk.ts"):                   tandem.RuntimeHistorySDK,
		filepath.Join("history", "usage.ts"):                 tandem.RuntimeHistoryUsage,
		filepath.Join("history", "prices.json"):              tandem.RuntimeHistoryPrices,
		filepath.Join("history", "runner.ts"):                tandem.RuntimeHistoryRunner,
		filepath.Join("history", "importers", "common.ts"):   tandem.RuntimeHistoryImporterCommon,
		filepath.Join("history", "importers", "claude.ts"):   tandem.RuntimeHistoryImporterClaude,
		filepath.Join("history", "importers", "codex.ts"):    tandem.RuntimeHistoryImporterCodex,
		filepath.Join("history", "importers", "pi.ts"):       tandem.RuntimeHistoryImporterPi,
		filepath.Join("history", "importers", "omp.ts"):      tandem.RuntimeHistoryImporterOMP,
		filepath.Join("history", "importers", "opencode.ts"): tandem.RuntimeHistoryImporterOpenCode,
		"tsconfig.json": tandem.RuntimeTSConfig,
	}
	for rel, contents := range files {
		path := filepath.Join(cfg.RuntimeRoot, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("provision history runtime: %w", err)
		}
		if err := os.WriteFile(path, contents, 0o644); err != nil {
			return fmt.Errorf("provision history runtime: %w", err)
		}
	}
	return nil
}

// ready reports whether sessionID's package (and, when browser MCP is
// enabled, the Playwright MCP server) is already installed.
func ready(cfg config.Config, p pin) bool {
	if !distExists(cfg.RuntimeRoot, p.dist) {
		return false
	}
	if cfg.Browser.MCPEnabled && !distExists(cfg.RuntimeRoot, playwrightPin.dist) {
		return false
	}
	return true
}

func distExists(root, rel string) bool {
	info, err := os.Stat(filepath.Join(root, rel))
	return err == nil && !info.IsDir()
}

// resolveBun returns the bun executable installs run with, downloading the
// managed runtime first when that is the configured mode.
func resolveBun(ctx context.Context, cfg config.Config, log io.Writer) (string, error) {
	if cfg.Bun.Managed {
		if err := bunruntime.Ensure(ctx, cfg.Bun.Root, cfg.Bun.Version, log); err != nil {
			return "", fmt.Errorf("provision managed bun: %w", err)
		}
		return cfg.Bun.Command, nil
	}
	command := cfg.Bun.Command
	if command == "" {
		command = "bun"
	}
	bun, err := exec.LookPath(command)
	if err != nil {
		return "", fmt.Errorf("provision runtime: bun is required (set settings.bun.mode to managed, or install bun): %w", err)
	}
	return bun, nil
}

func ensureRuntimeRoot(root string) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("provision runtime: %w", err)
	}
	pkgJSON := filepath.Join(root, "package.json")
	if _, err := os.Stat(pkgJSON); err == nil {
		return nil
	}
	minimal := []byte(`{"private":true,"name":"tandem-agent-runtime"}` + "\n")
	if err := os.WriteFile(pkgJSON, minimal, 0o644); err != nil {
		return fmt.Errorf("provision runtime package.json: %w", err)
	}
	return nil
}

// buildEnv copies the daemon's environment for a bun subprocess, prepending
// bun's directory onto PATH so package scripts that invoke `bun` resolve the
// runtime Tandem chose instead of whatever (if anything) is on the host PATH.
func buildEnv(cfg config.Config, bun string) []string {
	env := os.Environ()
	if !filepath.IsAbs(bun) {
		return env
	}
	bunDir := filepath.Dir(bun)
	out := make([]string, 0, len(env)+1)
	found := false
	for _, entry := range env {
		if len(entry) >= 5 && entry[:5] == "PATH=" {
			out = append(out, "PATH="+bunDir+string(os.PathListSeparator)+entry[5:])
			found = true
			continue
		}
		out = append(out, entry)
	}
	if !found {
		out = append(out, "PATH="+bunDir)
	}
	return out
}

func install(ctx context.Context, cfg config.Config, bun, spec string, log io.Writer) error {
	fmt.Fprintf(log, "tandem: installing %s in %s\n", spec, cfg.RuntimeRoot)
	// Each package is recorded in the RuntimeRoot package.json so a later
	// install of another agent's package does not prune this one.
	return bunAdd(ctx, cfg, bun, cfg.RuntimeRoot, spec, log)
}

// stageFile writes contents to path atomically unless it already holds them
// with mode.
func stageFile(path string, contents []byte, mode os.FileMode) error {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, contents) {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm() == mode {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(contents)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), mode)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		os.Remove(tmp.Name())
		return werr
	}
	slog.Info("staged runtime file", "path", path)
	return nil
}

// EnsureSlugger provisions Bun, transformers.js and the embedded session-title
// sidecar script, returning the bun executable and the script's path.
func EnsureSlugger(ctx context.Context, cfg config.Config, log io.Writer) (bun, script string, err error) {
	return ensureTransformersSidecar(ctx, cfg, log, SluggerScript, tandem.RuntimeSluggerServer)
}

// EnsureEmbedder provisions Bun, transformers.js and the embedded embeddings
// sidecar script, returning the bun executable and the script's path.
func EnsureEmbedder(ctx context.Context, cfg config.Config, log io.Writer) (bun, script string, err error) {
	return ensureTransformersSidecar(ctx, cfg, log, EmbedderScript, tandem.RuntimeEmbedderServer)
}

func ensureTransformersSidecar(ctx context.Context, cfg config.Config, log io.Writer, rel string, source []byte) (bun, script string, err error) {
	installMu.Lock()
	defer installMu.Unlock()
	bun, err = resolveBun(ctx, cfg, log)
	if err != nil {
		return "", "", err
	}
	if err := ensureRuntimeRoot(cfg.RuntimeRoot); err != nil {
		return "", "", err
	}
	if !distExists(cfg.RuntimeRoot, transformersPin.dist) {
		if err := install(ctx, cfg, bun, transformersPin.spec, log); err != nil {
			return "", "", err
		}
		if !distExists(cfg.RuntimeRoot, transformersPin.dist) {
			return "", "", fmt.Errorf("provision transformers.js: install completed without required module")
		}
	}
	script = filepath.Join(cfg.RuntimeRoot, rel)
	if err := stageFile(script, source, 0o644); err != nil {
		return "", "", fmt.Errorf("stage %s: %w", rel, err)
	}
	return bun, script, nil
}
