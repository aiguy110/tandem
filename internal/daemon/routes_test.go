package daemon

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddlermcp"
)

// Paddlers and orchestration share a path prefix, and paddlers register first.
func TestRoutesPreferTheMoreSpecificRegistration(t *testing.T) {
	answer := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, name) }
	}
	var r routes
	r.rest = answer("rest")
	r.prefix(paddlermcp.Path, answer("paddlers"))
	r.match(orchestration.HandlesPath, answer("orchestration"))
	r.exact(paddlermcp.Path+"timer_set/exact", answer("exact"))

	for path, want := range map[string]string{
		paddlermcp.Path + "timer_set":       "orchestration",
		paddlermcp.Path + "memory_add":      "paddlers",
		paddlermcp.Path + "timer_set/exact": "exact",
		"/":                                 "rest",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if got := w.Body.String(); got != want {
			t.Errorf("%s answered by %q, want %q", path, got, want)
		}
	}
}
