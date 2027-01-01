package daemon

import (
	"context"

	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/semantic"
)

// recordModelCalls starts the log of calls to models.
func (d *server) recordModelCalls(ctx context.Context) error {
	answers := &answerLog{}
	d.modelCalls = modelcall.NewRecorder(d.db, answers.called)
	d.onStop(func() { d.modelCalls.Close() })
	d.clientOptions.InferenceSettings = func(ctx context.Context) any {
		return inferenceSettings(ctx, d.cfg, d.inferenceRouter, answers)
	}
	return nil
}

// openInferenceKeys sets up the keys with which sessions and script runs reach the fleet's
// models through this host's /v1 routes (docs/inference.md).
func (d *server) openInferenceKeys(ctx context.Context) error {
	d.inferenceKeys = inference.NewKeys(d.token, d.db)
	d.inferenceKeys.SessionOpen = func(id string) bool {
		rec, err := d.db.Session(id)
		return err == nil && rec != nil && rec.ClosedAt == nil
	}
	d.inferenceURL = d.origin + "/v1"
	return nil
}

// openInference sets up the router to the models of this host and the fleet.
func (d *server) openInference(ctx context.Context) error {
	var builtinEmbedders []*inference.Builtin
	if d.cfg.Inference.SemanticSearch {
		builtin := inference.NewBuiltinCPU(d.cfg, d.stdout)
		d.onStop(func() { builtin.Close() })
		builtinEmbedders = append(builtinEmbedders, builtin)
	}
	d.inferenceRouter = inference.New(d.cfg.Inference, d.federationService, builtinEmbedders...)
	d.inferenceRouter.Calls = d.modelCalls
	// Set before any session starts, so before anything reads it.
	if judge := newTurnJudge(d.cfg.TurnTriage, d.inferenceRouter, d.modelCalls); judge != nil {
		d.attentionSources.judge = judge
	}
	d.inferenceHTTP = &inference.HTTP{Router: d.inferenceRouter, Keys: d.inferenceKeys}
	d.routes.match(inference.Handles, d.inferenceHTTP.ServeHTTP)
	d.routes.exact(inference.KeysAdminPath, d.inferenceHTTP.ServeKeysAdmin)
	d.clientOptions.Inference = d.inferenceRouter
	return nil
}

// startSemanticSearch starts the semantic session-search index. Without it
// clientOptions.Semantic stays a nil interface.
func (d *server) startSemanticSearch(ctx context.Context) error {
	if d.cfg.Inference.SemanticSearch {
		indexer := semantic.New(semantic.Options{
			Store: d.db, Embedder: d.inferenceRouter, Model: inference.BuiltinModel,
		})
		d.agents.SetSemantic(indexer)
		d.clientOptions.Semantic = indexer
		go indexer.Run(ctx)
	}
	return nil
}
