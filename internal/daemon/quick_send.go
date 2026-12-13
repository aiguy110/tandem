package daemon

import (
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
)

// quickSend serves wsserver's quick-send commands: the orchestration service
// queues messages, and the store keeps the user's target preferences.
type quickSend struct {
	*orchestration.Service
	*store.Store
}
