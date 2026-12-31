package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/turnread"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// Requests one host makes of another so that its scripts can follow sessions
// there (docs/session-overview.md, "Other hosts"). federation.commandLevels
// says which access each needs.
const (
	hostReadEvents    = "read_events"
	hostReadTurn      = "read_turn"
	hostReadAttention = "read_attention"
	hostMarkTurn      = "mark_turn_handled"

	hostRequestTimeout = 30 * time.Second
	// hostNameLimit bounds a name another host reports, in characters.
	hostNameLimit = 200
)

type eventsRequest struct {
	After *store.EventCursor `json:"after,omitempty"`
	Kinds []string           `json:"kinds"`
}

// hostClient makes those requests.
type hostClient struct{ *messaging.Service }

// resolve turns a host's name or ID, as an agent wrote it, into its node ID,
// or "" for this host.
func (c hostClient) resolve(host string) (string, error) {
	if host = strings.TrimSpace(host); host == "" {
		return "", nil
	}
	nodeID, local, err := c.MatchHost(host)
	if err != nil || local {
		return "", err
	}
	return nodeID, nil
}

// request runs command on the host nodeID and decodes its result into out.
func (c hostClient) request(ctx context.Context, nodeID, command string, request, out any) error {
	ctx, cancel := context.WithTimeout(ctx, hostRequestTimeout)
	defer cancel()
	raw, err := c.CallHost(ctx, nodeID, map[string]any{"t": command, "request": request})
	if err != nil {
		return fmt.Errorf("%s on host %s: %w", command, nodeID, err)
	}
	var reply struct {
		T      string          `json:"t"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("invalid reply from host %s: %w", nodeID, err)
	}
	if reply.Error != "" {
		return fmt.Errorf("host %s: %s", nodeID, reply.Error)
	}
	if reply.T != wsserver.HostResult {
		return fmt.Errorf("host %s does not know %s (reply %q); upgrade it", nodeID, command, reply.T)
	}
	if err := json.Unmarshal(reply.Result, out); err != nil {
		return fmt.Errorf("invalid %s result from host %s: %w", command, nodeID, err)
	}
	return nil
}

// forward runs command on the named host. local reports that this host was
// named, so the caller serves it.
func (c hostClient) forward(ctx context.Context, host, command string, request any) (result json.RawMessage, local bool, err error) {
	nodeID, err := c.resolve(host)
	if err != nil || nodeID == "" {
		return nil, err == nil, err
	}
	err = c.request(ctx, nodeID, command, request, &result)
	return result, false, err
}

func (c hostClient) readEvents(ctx context.Context, nodeID string, after *store.EventCursor, kinds []string) (page orchestration.EventPage, err error) {
	err = c.request(ctx, nodeID, hostReadEvents, eventsRequest{After: after, Kinds: kinds}, &page)
	return page, err
}

// hostServer answers them.
type hostServer struct {
	events func(*store.EventCursor, []string) (orchestration.EventPage, error)
	turns  turnread.Store
	cards  *attention.Feed
	marks  turnHandler
	selfID func() string
}

// serve runs one request from the host origin, which has the access the
// command needs.
func (h hostServer) serve(command, origin string, raw json.RawMessage) (any, error) {
	decode := func(into any) error {
		if json.Unmarshal(raw, into) != nil {
			return fmt.Errorf("%s: invalid request", command)
		}
		return nil
	}
	switch command {
	case hostReadEvents:
		var req eventsRequest
		if err := decode(&req); err != nil {
			return nil, err
		}
		return h.events(req.After, req.Kinds)
	case hostReadTurn:
		var req turnread.Request
		if err := decode(&req); err != nil {
			return nil, err
		}
		toolChars, err := req.Validate()
		if err != nil {
			return nil, err
		}
		return turnread.Read(h.turns, req.SessionID, req.PromptID, toolChars)
	case hostReadAttention:
		var req attention.ListQuery
		if err := decode(&req); err != nil {
			return nil, err
		}
		if err := req.Validate(); err != nil {
			return nil, err
		}
		return h.cards.Summaries(req), nil
	case hostMarkTurn:
		var req attention.RemoteHandleRequest
		if err := decode(&req); err != nil {
			return nil, err
		}
		return h.mark(origin, req)
	}
	return nil, fmt.Errorf("unknown host request %q", command)
}

// mark applies a mark by a script or paddler on the host origin, which
// answers for who that is and for what it says covers the turn elsewhere.
func (h hostServer) mark(origin string, req attention.RemoteHandleRequest) (attention.HandleResult, error) {
	refuse := func(err error) (attention.HandleResult, error) { return attention.HandleResult{}, err }
	if origin == "" {
		return refuse(errors.New("only another host can send this mark"))
	}
	by := req.By
	by.Host = origin
	if by.Name = boundName(by.Name); by.Kind != "script" && by.Kind != "paddler" || by.ID == "" || utf8.RuneCountInString(by.ID) > hostNameLimit || by.Name == "" {
		return refuse(errors.New("the mark does not say which script or paddler made it"))
	}
	if c := req.CoveredBy; c != nil && c.Host == h.selfID() {
		c.Host = ""
	}
	if err := req.Validate(); err != nil {
		return refuse(err)
	}
	if c := req.CoveredBy; c != nil {
		if c.Host == "" {
			if err := h.marks.nameCover(c); err != nil {
				return refuse(err)
			}
		} else {
			for _, id := range []string{c.Host, c.Dashboard, c.SessionID, c.PromptID} {
				if utf8.RuneCountInString(id) > hostNameLimit {
					return refuse(errors.New("coveredBy is too long"))
				}
			}
			c.Name = boundName(c.Name)
		}
	}
	mark := attention.TurnHandled{By: by, Reason: req.Reason, CoveredBy: req.CoveredBy, At: time.Now().UnixMilli()}
	result, err := h.marks.markHandled(req.SessionID, req.PromptID, mark, h.marks.readSeq)
	if err == nil {
		logMark(req.HandleRequest, mark, result)
	}
	return result, err
}

func boundName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if utf8.RuneCountInString(name) > hostNameLimit {
		name = string([]rune(name)[:hostNameLimit])
	}
	return name
}

// readableHosts lists the connected hosts whose policy lets this one read
// them, by node ID.
func readableHosts(fed *federation.Service) []orchestration.RemoteHost {
	names := fed.HostNames()
	var out []orchestration.RemoteHost
	seen := map[string]bool{fed.SelfID(): true}
	for _, h := range fed.Hosts() {
		if h.Local || h.NodeID == "" || h.Status != "connected" || seen[h.NodeID] {
			continue
		}
		// A host that does not report its access decides when it is asked.
		if level, err := federation.ParseLevel(h.Access); err == nil && level < federation.LevelView {
			continue
		}
		seen[h.NodeID] = true
		name := names[h.ID]
		if name == "" {
			name = h.Name
		}
		if name == "" {
			name = h.NodeID
		}
		out = append(out, orchestration.RemoteHost{ID: h.NodeID, Name: name})
	}
	return out
}

// followHosts tells orchestration when another host logged events or the
// hosts changed. The returned func stops it.
func followHosts(fed *federation.Service, orch *atomic.Pointer[orchestration.Service]) func() {
	return fed.Subscribe(func(routeID string, payload json.RawMessage) {
		svc := orch.Load()
		if svc == nil {
			return
		}
		var message struct {
			T string `json:"t"`
		}
		if json.Unmarshal(payload, &message) != nil {
			return
		}
		switch message.T {
		case wsserver.EventsLogged, "federation_host_connected":
			for _, h := range fed.Hosts() {
				if h.ID == routeID && h.NodeID != "" {
					svc.RemoteEventsLogged(h.NodeID)
					return
				}
			}
			slog.Debug("reading every host's events: one without a known node ID reported some", "host_id", routeID)
			svc.SubscriptionsChanged()
		case "federation_hosts_changed", "hosts":
			svc.RemoteHostsChanged()
		}
	})
}
