package wsserver

import "github.com/aiguy110/tandem/internal/semantic"

// SemanticIndex reports the semantic history indexer's progress.
type SemanticIndex interface {
	Status() semantic.Status
	// Warm readies the embedder for a search about to come.
	Warm()
}

func newEmbeddingStatus(index SemanticIndex) embeddingStatus {
	if index == nil {
		return embeddingStatus{State: "disabled"}
	}
	status := index.Status()
	return embeddingStatus{State: status.State, Status: &status}
}
