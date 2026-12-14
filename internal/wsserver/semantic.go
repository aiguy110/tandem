package wsserver

import "github.com/aiguy110/tandem/internal/semantic"

// SemanticIndex reports the semantic history indexer's progress.
type SemanticIndex interface {
	Status() semantic.Status
}

func embeddingStatusEnvelope(status *semantic.Status) map[string]any {
	if status == nil {
		return map[string]any{"t": "embedding_status", "status": map[string]any{"state": "disabled"}}
	}
	return map[string]any{"t": "embedding_status", "status": status}
}
