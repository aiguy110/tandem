package inference

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/sidecar"
)

// BuiltinModel is the embedding model every host can compute on its own CPU:
// EmbeddingGemma 300M, fp32 ONNX, pinned to one revision.
const BuiltinModel = "embeddinggemma-300m"

const (
	builtinBaseURL = "https://huggingface.co/onnx-community/embeddinggemma-300m-ONNX/resolve/5090578d9565bb06545b4552f76e6bc2c93e4a66/"
	// builtinIdleTimeout frees the sidecar's memory (~1.5 GB) between
	// backfills; search queries restart it in about a second.
	builtinIdleTimeout = 10 * time.Minute
)

var builtinModelFiles = []sidecar.ModelFile{
	{URL: builtinBaseURL + "config.json", Rel: "config.json", SHA256: "6e1f06404b7163e0325ed2ea3e6781cde50f4a50b31780a95ad0d30e8404d77b", Size: 1765},
	{URL: builtinBaseURL + "tokenizer_config.json", Rel: "tokenizer_config.json", SHA256: "3ca953eea6c3c9fcda9cf3df22949ff18b216f7c74bd6459230f3f1013953f3a", Size: 1156830},
	{URL: builtinBaseURL + "special_tokens_map.json", Rel: "special_tokens_map.json", SHA256: "2f7b0adf4fb469770bb1490e3e35df87b1dc578246c5e7e6fc76ecf33213a397", Size: 662},
	{URL: builtinBaseURL + "added_tokens.json", Rel: "added_tokens.json", SHA256: "50b2f405ba56a26d4913fd772089992252d7f942123cc0a034d96424221ba946", Size: 35},
	{URL: builtinBaseURL + "tokenizer.json", Rel: "tokenizer.json", SHA256: "4dda02faaf32bc91031dc8c88457ac272b00c1016cc679757d1c441b248b9c47", Size: 20323312},
	{URL: builtinBaseURL + "onnx/model.onnx", Rel: filepath.Join("onnx", "model.onnx"), SHA256: "ea91fd315a7c152d427d231746f0f811a1ac93beaba656abfdf2b24e091265e4", Size: 479932},
	{URL: builtinBaseURL + "onnx/model.onnx_data", Rel: filepath.Join("onnx", "model.onnx_data"), SHA256: "ef835ae565d8695236652475903078e8ed794c7c35faf1164d78ec3238e8a88d", Size: 1234521088},
}

// Builtin is a provider this host runs itself, tried only after configured
// endpoints and other hosts. It serves only this host's own user.
type Builtin struct {
	e     *upstream
	close func()
}

// Close stops the builtin's process.
func (b *Builtin) Close() { b.close() }

// NewBuiltinCPU returns BuiltinModel computed in a Bun sidecar on this host's
// CPU. The model (~1.26 GB) and runtime are downloaded on first use.
func NewBuiltinCPU(cfg config.Config, log io.Writer) *Builtin {
	modelDir := filepath.Join(cfg.Home, "models", BuiltinModel)
	socket := filepath.Join(cfg.Home, "embedder.sock")
	threads := max(1, min(4, runtime.NumCPU()/2))
	proc := sidecar.New(sidecar.Options{
		Name:   "embedder",
		Socket: socket,
		Provision: func(ctx context.Context) (string, string, error) {
			if err := sidecar.EnsureModel(ctx, modelDir, builtinModelFiles); err != nil {
				return "", "", fmt.Errorf("builtin embedder: %w", err)
			}
			bun, script, err := runtimeinstall.EnsureEmbedder(ctx, cfg, log)
			if err != nil {
				return "", "", fmt.Errorf("builtin embedder: provision sidecar runtime: %w", err)
			}
			return bun, script, nil
		},
		Env: []string{
			"TANDEM_EMBEDDER_SOCKET=" + socket,
			"TANDEM_EMBEDDER_MODEL_DIR=" + modelDir,
			fmt.Sprintf("TANDEM_EMBEDDER_THREADS=%d", threads),
		},
		IdleTimeout: builtinIdleTimeout,
		Log:         log,
	})
	return &Builtin{
		e:     &upstream{model: BuiltinModel, tag: "cpu", builtin: true, endpoint: "http://embedder/v1/embeddings", do: proc.Do},
		close: proc.Close,
	}
}
