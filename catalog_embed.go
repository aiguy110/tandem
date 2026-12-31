// Package tandem exposes build-time assets shared by the native daemon.
package tandem

import "embed"

// DefaultCatalog is the checked-in agent catalog embedded verbatim.
//
//go:embed config.yml.example
var DefaultCatalog []byte

// ReleaseNotes holds the written notes of each release, which updater.LoadNotes
// parses.
//
//go:embed docs/releases/v*.md
var ReleaseNotes embed.FS

// RuntimePackageJSON and RuntimePackageLock describe the locked Node runtime
// provisioned by standalone binaries under TANDEM_HOME.
//
//go:embed runtime/package.json
var RuntimePackageJSON []byte

//go:embed runtime/package-lock.json
var RuntimePackageLock []byte

// History importer sources are copied into a standalone installation's managed
// runtime before the first importer invocation.
//
//go:embed runtime/history/sdk.ts
var RuntimeHistorySDK []byte

//go:embed runtime/history/usage.ts
var RuntimeHistoryUsage []byte

// RuntimeHistoryPrices is the price list Tandem and its runtime history
// importers estimate call costs from (scripts/export-model-prices.ts).
//
//go:embed runtime/history/prices.json
var RuntimeHistoryPrices []byte

//go:embed runtime/history/runner.ts
var RuntimeHistoryRunner []byte

//go:embed runtime/history/importers/common.ts
var RuntimeHistoryImporterCommon []byte

//go:embed runtime/history/importers/claude.ts
var RuntimeHistoryImporterClaude []byte

//go:embed runtime/history/importers/codex.ts
var RuntimeHistoryImporterCodex []byte

// pi.ts parses the Pi session format omp.ts reuses; a custom `pi` agent entry
// can also name it as its history parser.
//
//go:embed runtime/history/importers/pi.ts
var RuntimeHistoryImporterPi []byte

//go:embed runtime/history/importers/omp.ts
var RuntimeHistoryImporterOMP []byte

//go:embed runtime/history/importers/opencode.ts
var RuntimeHistoryImporterOpenCode []byte

//go:embed runtime/tsconfig.json
var RuntimeTSConfig []byte

// RuntimeSluggerServer is the session-title model sidecar autotitle runs on Bun.
//
//go:embed runtime/slugger/server.ts
var RuntimeSluggerServer []byte

// RuntimeEmbedderServer is the embeddings sidecar the builtin CPU embedder
// runs on Bun.
//
//go:embed runtime/embedder/server.ts
var RuntimeEmbedderServer []byte

// RuntimeOMPInferenceExtension registers the fleet's chat models as an omp
// provider in omp sessions Tandem launches.
//
//go:embed runtime/omp/tandem-inference.ts
var RuntimeOMPInferenceExtension []byte
