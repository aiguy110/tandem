package daemon

import (
	"context"
	"net/http"
	"strings"
)

// routes sends a request to the feature that registered its path. Features
// register while the daemon starts; after openClients the table is read-only.
type routes struct {
	paths    map[string]http.HandlerFunc
	matches  []matchRoute
	prefixes []matchRoute
	rest     http.Handler // the UI and its API
}

type matchRoute struct {
	match  func(path string) bool
	handle http.HandlerFunc
}

// exact serves one path. It wins over match and prefix.
func (r *routes) exact(path string, handle http.HandlerFunc) {
	if _, taken := r.paths[path]; taken {
		panic("two handlers for " + path)
	}
	if r.paths == nil {
		r.paths = map[string]http.HandlerFunc{}
	}
	r.paths[path] = handle
}

// match serves the paths a service claims itself. It wins over prefix.
func (r *routes) match(match func(path string) bool, handle http.HandlerFunc) {
	r.matches = append(r.matches, matchRoute{match, handle})
}

// prefix serves every path that starts with prefix.
func (r *routes) prefix(prefix string, handle http.HandlerFunc) {
	r.prefixes = append(r.prefixes, matchRoute{hasPrefix(prefix), handle})
}

func (r *routes) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.find(req.URL.Path).ServeHTTP(w, req)
}

func (r *routes) find(path string) http.Handler {
	if handle := r.paths[path]; handle != nil {
		return handle
	}
	for _, table := range [][]matchRoute{r.matches, r.prefixes} {
		for _, route := range table {
			if route.match(path) {
				return route.handle
			}
		}
	}
	return r.rest
}

// cardAction handles the buttons on one feature's notification cards. It
// returns the session the button leads to, if any.
type cardAction struct {
	match func(id, action string) bool
	run   func(ctx context.Context, id, action string) (sessionID string, err error)
}

func (d *server) onNotificationAction(match func(id, action string) bool, run func(ctx context.Context, id, action string) (string, error)) {
	d.cardActions = append(d.cardActions, cardAction{match, run})
}

// matchID picks cards by ID alone.
func matchID(match func(id string) bool) func(id, action string) bool {
	return func(id, _ string) bool { return match(id) }
}

// idPrefix picks cards whose ID starts with prefix.
func idPrefix(prefix string) func(id, action string) bool {
	return matchID(hasPrefix(prefix))
}

func hasPrefix(prefix string) func(string) bool {
	return func(s string) bool { return strings.HasPrefix(s, prefix) }
}

func (d *server) notificationAction(ctx context.Context, id, action string) (string, error) {
	if sessionID, handled, err := d.federationService.HandleNotificationAction(ctx, id, action); handled {
		return sessionID, err
	}
	for _, card := range d.cardActions {
		if card.match(id, action) {
			return card.run(ctx, id, action)
		}
	}
	return d.updateService.HandleAction(ctx, id, action)
}
