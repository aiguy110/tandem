package runtimeinstall

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
)

var ompManifest = BlessedManifest{Schema: 1, UpstreamPackage: "@oh-my-pi/pi-coding-agent", UpstreamVersion: "19.4.9",
	Reason: "Carries ACP changes", UpstreamPRs: []int{15043}, PackageDir: "packages/coding-agent", BuildScript: "tandem:build"}

// defaultForkRemote serves a fork branch carrying manifest under an https
// remote (fork records must be https), rewritten by git to a local origin.
func defaultForkRemote(t *testing.T, manifest *BlessedManifest) (config.ACPFork, string) {
	t.Helper()
	origin, tip := blessedOrigin(t, manifest)
	const remote = "https://fork.example.invalid/oh-my-pi"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+origin+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", remote)
	return config.ACPFork{Repo: remote, Ref: "tandem"}, tip
}

// stubDefaultForkBuild records which agents were built and fails with err.
func stubDefaultForkBuild(t *testing.T, err error) *[]string {
	t.Helper()
	built := &[]string{}
	old := buildDefaultFork
	buildDefaultFork = func(_ context.Context, _ config.Config, agent string, _ io.Writer) error {
		*built = append(*built, agent)
		return err
	}
	t.Cleanup(func() { buildDefaultFork = old })
	return built
}

func defaultForkApplied(t *testing.T, cfg config.Config) bool {
	t.Helper()
	applied, err := config.ACPForkDefaultApplied(cfg.Home, "omp")
	if err != nil {
		t.Fatal(err)
	}
	return applied
}

func TestDefaultForkIsAppliedOnceAndRetiringItSticks(t *testing.T) {
	def, tip := defaultForkRemote(t, &ompManifest)
	built := stubDefaultForkBuild(t, nil)
	cfg := config.Config{Home: t.TempDir(), RuntimeRoot: t.TempDir()}

	if err := ensureDefaultFork(context.Background(), cfg, "omp", def, io.Discard); err != nil {
		t.Fatal(err)
	}
	fork, tracked, err := ForkFor(cfg, "omp")
	if err != nil || !tracked {
		t.Fatalf("default fork not tracked: tracked=%v err=%v", tracked, err)
	}
	if fork.Repo != def.Repo || fork.Ref != "tandem" || fork.Commit != tip || fork.UpstreamVersion != "19.4.9" ||
		fork.PackageDir != "packages/coding-agent" || fork.BuildScript != "tandem:build" {
		t.Fatalf("default fork = %+v, want the branch tip %s pinned from its manifest", fork, tip)
	}
	if len(*built) != 1 || !defaultForkApplied(t, cfg) {
		t.Fatalf("built=%v applied=%v, want one build and the default marked applied", *built, defaultForkApplied(t, cfg))
	}

	// `tandem acp upstream omp` drops the record; the default must not return.
	if _, _, err := config.DeleteACPFork(cfg.Home, "omp"); err != nil {
		t.Fatal(err)
	}
	if err := ensureDefaultFork(context.Background(), cfg, "omp", def, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, tracked, _ := ForkFor(cfg, "omp"); tracked || len(*built) != 1 {
		t.Fatalf("retired default was re-applied: tracked=%v built=%v", tracked, *built)
	}
}

func TestDefaultForkKeepsAnOperatorFork(t *testing.T) {
	built := stubDefaultForkBuild(t, nil)
	cfg := config.Config{Home: t.TempDir(), RuntimeRoot: t.TempDir()}
	mine := config.ACPFork{Repo: "https://github.com/me/oh-my-pi", Ref: "mine", Commit: "aaaaaaa",
		UpstreamPackage: "@oh-my-pi/pi-coding-agent", UpstreamVersion: "19.4.0"}
	if _, err := config.SaveACPFork(cfg.Home, "omp", mine); err != nil {
		t.Fatal(err)
	}
	// An unreachable default: the operator's record must short-circuit any fetch.
	def := config.ACPFork{Repo: "https://fork.example.invalid/unreachable", Ref: "tandem"}
	if err := ensureDefaultFork(context.Background(), cfg, "omp", def, io.Discard); err != nil {
		t.Fatal(err)
	}
	fork, _, _ := ForkFor(cfg, "omp")
	if fork.Repo != mine.Repo || fork.Commit != mine.Commit || len(*built) != 0 || !defaultForkApplied(t, cfg) {
		t.Fatalf("fork=%+v built=%v applied=%v, want the operator's fork kept and the default marked applied", fork, *built, defaultForkApplied(t, cfg))
	}
}

func TestDefaultForkThatFailsToBuildIsDroppedAndRetried(t *testing.T) {
	def, tip := defaultForkRemote(t, &ompManifest)
	stubDefaultForkBuild(t, errors.New("bun install failed"))
	cfg := config.Config{Home: t.TempDir(), RuntimeRoot: t.TempDir()}

	if err := ensureDefaultFork(context.Background(), cfg, "omp", def, io.Discard); err == nil {
		t.Fatal("expected the build failure to be reported")
	}
	if _, tracked, _ := ForkFor(cfg, "omp"); tracked || defaultForkApplied(t, cfg) {
		t.Fatalf("tracked=%v applied=%v, want an unbuildable default dropped and left to retry", tracked, defaultForkApplied(t, cfg))
	}

	stubDefaultForkBuild(t, nil)
	if err := ensureDefaultFork(context.Background(), cfg, "omp", def, io.Discard); err != nil {
		t.Fatal(err)
	}
	if fork, tracked, _ := ForkFor(cfg, "omp"); !tracked || fork.Commit != tip || !defaultForkApplied(t, cfg) {
		t.Fatalf("retry: fork=%+v tracked=%v applied=%v", fork, tracked, defaultForkApplied(t, cfg))
	}
}

func TestDefaultForkRetiredOrUnpublishedIsNotTracked(t *testing.T) {
	retired := ompManifest
	retired.RetiredFor = "^19.5.0"
	for _, tc := range []struct {
		name        string
		manifest    *BlessedManifest
		wantErr     bool
		wantApplied bool
	}{
		// Nothing to adopt yet: retry once a tree is published.
		{name: "no manifest", manifest: nil, wantErr: true, wantApplied: false},
		// Upstream carries the change: the default is settled without a fork.
		{name: "retired", manifest: &retired, wantErr: false, wantApplied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, _ := defaultForkRemote(t, tc.manifest)
			built := stubDefaultForkBuild(t, nil)
			cfg := config.Config{Home: t.TempDir(), RuntimeRoot: t.TempDir()}
			err := ensureDefaultFork(context.Background(), cfg, "omp", def, io.Discard)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if _, tracked, _ := ForkFor(cfg, "omp"); tracked || len(*built) != 0 || defaultForkApplied(t, cfg) != tc.wantApplied {
				t.Fatalf("tracked=%v built=%v applied=%v, want untracked, unbuilt, applied=%v", tracked, *built, defaultForkApplied(t, cfg), tc.wantApplied)
			}
		})
	}
}
