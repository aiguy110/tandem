package acpadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/agentadapter"
)

// Driving subagent sessions (docs/subagents.md). A child's turn is a client
// turn of its own on the shared connection: a session/prompt with the
// child's id that runs alongside the main session's turn, with its own
// pending request, stop reason, and status, which goes to the child's
// session. It never takes the main prompt gate, the main turn's cancellation
// state, its client-service context, or the autonomous-turn tracker, so the
// parent's status and queue are untouched and the parent's Interrupt does
// not reach it.

// subagentLink is one child announced on this connection.
type subagentLink struct {
	// parent is the ACP id of the stream that announced the child, "" for
	// the main session.
	parent string
	// state is the child's last announced work state.
	state string
}

// childTurn counts the client turns in flight on one child.
type childTurn struct {
	active int
	// cancels counts CancelSubagent calls; a turn prepared before one of
	// them settles as cancelled instead of being sent.
	cancels int
}

const (
	invalidRequest   = -32600
	resourceNotFound = -32002
	// sendToParentMethod is omp's extension handing a subagent's result to
	// its parent agent (FORK.md, "Driving subagent sessions").
	sendToParentMethod = "_omp/subagent/send_to_parent"
)

var _ agentadapter.SubagentController = (*Adapter)(nil)

func subagentPromptBlocks(blocks []agentadapter.PromptBlock) []PromptBlock {
	out := make([]PromptBlock, len(blocks))
	for i, b := range blocks {
		out[i] = PromptBlock{Type: b.Type, Text: b.Text, AssetID: b.AssetID, MIMEType: b.MIMEType, Name: b.Name}
	}
	return out
}

func (a *Adapter) childLink(externalID string) (subagentLink, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	link := a.children[externalID]
	if link == nil {
		return subagentLink{}, false
	}
	return *link, true
}

func errChildNotLive(externalID string) error {
	return fmt.Errorf("%w: %s is not live on this agent connection", agentadapter.ErrSubagentUnavailable, externalID)
}

// ValidateSubagentPrompt resolves blocks for a child's prompt without
// starting a turn; images are the assets of the child's Tandem session.
func (a *Adapter) ValidateSubagentPrompt(sessionID string, blocks []agentadapter.PromptBlock) error {
	_, err := a.resolvePromptFor(sessionID, subagentPromptBlocks(blocks))
	return err
}

// PromptSubagent runs one client turn on an announced child: session/prompt
// with the child's id. omp steers a running child or revives an idle one and
// answers when that turn ends; the child's updates stream under its id
// meanwhile. The child's session reports working from now until the turn
// ends, unless the child is then still announced busy.
func (a *Adapter) PromptSubagent(ctx context.Context, externalID, sessionID string, blocks []agentadapter.PromptBlock) (stopReason string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a.ctx.Err() != nil {
		return "", errors.New("acp adapter is closed")
	}
	if len(blocks) == 0 {
		return "", errors.New("prompt must contain at least one block")
	}
	if _, ok := a.childLink(externalID); !ok {
		return "", errChildNotLive(externalID)
	}
	wire, err := a.resolvePromptFor(sessionID, subagentPromptBlocks(blocks))
	if err != nil {
		return "", err
	}
	cancels := a.beginChildTurn(externalID)
	defer func() { a.endChildTurn(externalID, stopReason) }()
	started := time.Now()
	slog.Info("acp subagent prompt started", "session", a.cfg.SessionID, "child_session", externalID, "subagent_session", sessionID, "blocks", len(blocks))
	if a.childTurnCancelled(externalID, cancels) {
		// Like the main turn: an agent ignores a cancel for a turn it never
		// saw, so a turn interrupted while it was prepared is not sent.
		slog.Info("acp subagent prompt cancelled before dispatch", "session", a.cfg.SessionID, "child_session", externalID)
		return "cancelled", nil
	}
	var response struct {
		StopReason string `json:"stopReason"`
	}
	if err := a.tr.Call(ctx, "session/prompt", map[string]any{"sessionId": externalID, "prompt": wire}, &response); err != nil {
		if rpcErr := subagentUnavailable(err); rpcErr != nil {
			slog.Warn("acp subagent can no longer take messages", "session", a.cfg.SessionID, "child_session", externalID, "code", rpcErr.Code, "error", rpcErr.Message)
			return "", fmt.Errorf("%w: %s", agentadapter.ErrSubagentUnavailable, rpcErr.Message)
		}
		slog.Warn("acp subagent prompt failed", "session", a.cfg.SessionID, "child_session", externalID, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
		return "", fmt.Errorf("acp session/prompt: %w", err)
	}
	stopReason = response.StopReason
	if stopReason == "" {
		stopReason = "end_turn"
	}
	slog.Info("acp subagent prompt completed", "session", a.cfg.SessionID, "child_session", externalID, "stop_reason", stopReason, "elapsed_ms", time.Since(started).Milliseconds())
	return stopReason, nil
}

// subagentUnavailable returns the agent's refusal of a child that can no
// longer take messages: omp's -32600 `subagent_unavailable`, or a child the
// agent no longer knows (-32002).
func subagentUnavailable(err error) *acp.RPCError {
	var rpcErr *acp.RPCError
	if !errors.As(err, &rpcErr) {
		return nil
	}
	if rpcErr.Code == resourceNotFound {
		return rpcErr
	}
	var data struct {
		Reason string `json:"reason"`
	}
	if rpcErr.Code != invalidRequest || json.Unmarshal(rpcErr.Data, &data) != nil || data.Reason != "subagent_unavailable" {
		return nil
	}
	return rpcErr
}

// beginChildTurn records a client turn on the child and reports the child
// working. It returns the child's cancel count the turn starts from.
func (a *Adapter) beginChildTurn(externalID string) int {
	a.mu.Lock()
	if a.childTurns == nil {
		a.childTurns = make(map[string]*childTurn)
	}
	turn := a.childTurns[externalID]
	if turn == nil {
		turn = &childTurn{}
		a.childTurns[externalID] = turn
	}
	turn.active++
	cancels := turn.cancels
	a.mu.Unlock()
	a.pushChild(externalID, map[string]any{"kind": "status", "status": "working"})
	return cancels
}

func (a *Adapter) childTurnCancelled(externalID string, since int) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	turn := a.childTurns[externalID]
	return turn != nil && turn.cancels != since
}

// endChildTurn settles a client turn on the child. After the last one the
// child goes idle, unless its last announced state is still busy (another
// run started meanwhile, or the agent never answered for it).
func (a *Adapter) endChildTurn(externalID, stopReason string) {
	// The transport hands the response over ahead of readLoop's backlog;
	// let the turn's own updates land before its end.
	a.flushAsideUpdates()
	a.mu.Lock()
	last := true
	if turn := a.childTurns[externalID]; turn != nil {
		turn.active--
		if last = turn.active <= 0; last {
			delete(a.childTurns, externalID)
		}
	}
	state := ""
	if link := a.children[externalID]; link != nil {
		state = link.state
	}
	a.mu.Unlock()
	if last && state != "running" && state != "requires_action" {
		status := map[string]any{"kind": "status", "status": "idle", "stopReason": stopReason}
		a.pushChild(externalID, status)
	}
}

// CancelSubagent stops only the child's current run: session/cancel with the
// child's id. Its open permission requests are answered cancelled.
func (a *Adapter) CancelSubagent(externalID string) error {
	if _, ok := a.childLink(externalID); !ok {
		return errChildNotLive(externalID)
	}
	a.mu.Lock()
	active := 0
	if turn := a.childTurns[externalID]; turn != nil {
		turn.cancels++
		active = turn.active
	}
	var permissions []pendingPermission
	for reqID, pending := range a.permissions {
		if pending.sessionID == externalID {
			permissions = append(permissions, pending)
			delete(a.permissions, reqID)
		}
	}
	a.mu.Unlock()
	slog.Info("acp subagent cancel requested", "session", a.cfg.SessionID, "child_session", externalID, "client_turns", active, "permissions", len(permissions))
	for _, pending := range permissions {
		if err := a.tr.Respond(pending.wireID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}); err != nil {
			return err
		}
	}
	return a.tr.Notify("session/cancel", map[string]any{"sessionId": externalID})
}

type sendToParentResult struct {
	Delivery   string `json:"delivery"`
	StopReason string `json:"stopReason"`
}

type rootHandoff struct {
	child, text string
	received    chan struct{}
}

// SendSubagentToParent hands a child's latest reply, or text, to its parent
// agent through omp's `_omp/subagent/send_to_parent`.
//
// omp answers a message for an idle root with a client turn on the root,
// whose response comes only when that turn ends. The adapter owns the root's
// turn for it as a prompt would, including cancellation and client services.
// The call returns once the root transcript confirms
// receipt of the child's message. A busy root or a subagent parent takes the
// message without a turn of Tandem's.
func (a *Adapter) SendSubagentToParent(ctx context.Context, externalID, text string) (agentadapter.SubagentDelivery, error) {
	if err := ctx.Err(); err != nil {
		return agentadapter.SubagentDelivery{}, err
	}
	if a.ctx.Err() != nil {
		return agentadapter.SubagentDelivery{}, errors.New("acp adapter is closed")
	}
	link, ok := a.childLink(externalID)
	if !ok {
		return agentadapter.SubagentDelivery{}, errChildNotLive(externalID)
	}
	a.mu.RLock()
	supported := a.subagentSendToParent
	a.mu.RUnlock()
	if !supported {
		return agentadapter.SubagentDelivery{}, errors.New("this agent cannot send a subagent's result to its parent")
	}
	params := map[string]any{"sessionId": externalID}
	withText := strings.TrimSpace(text) != ""
	if withText {
		params["text"] = text
	}
	if link.parent == "" {
		select {
		case <-a.promptGate:
			if !a.autonomousWorking() {
				return a.sendToParentTurn(ctx, externalID, params)
			}
			a.promptGate <- struct{}{}
		default:
		}
	}
	started := time.Now()
	slog.Info("acp subagent send_to_parent", "session", a.cfg.SessionID, "child_session", externalID, "parent_session", link.parent, "with_text", withText)
	var result sendToParentResult
	if err := a.tr.Call(ctx, sendToParentMethod, params, &result); err != nil {
		err = sendToParentError(err)
		slog.Warn("acp subagent send_to_parent failed", "session", a.cfg.SessionID, "child_session", externalID, "error", err)
		return agentadapter.SubagentDelivery{}, err
	}
	if result.Delivery == "turn" {
		// The root went idle between the check and omp's: its turn ran
		// without Tandem owning it, seen only as autonomous activity.
		slog.Warn("acp subagent send_to_parent ran a root turn Tandem did not own", "session", a.cfg.SessionID, "child_session", externalID, "stop_reason", result.StopReason)
	}
	slog.Info("acp subagent result sent to its parent", "session", a.cfg.SessionID, "child_session", externalID, "delivery", result.Delivery, "elapsed_ms", time.Since(started).Milliseconds())
	return agentadapter.SubagentDelivery{Delivery: result.Delivery, StopReason: result.StopReason}, nil
}

// sendToParentTurn runs a send_to_parent that opens a turn on the idle root.
// The caller took promptGate; the turn releases it when omp answers.
func (a *Adapter) sendToParentTurn(ctx context.Context, externalID string, params map[string]any) (agentadapter.SubagentDelivery, error) {
	// The turn outlives the caller: it ends when omp answers.
	stopServices := a.resetServiceContext(a.ctx)
	text, _ := params["text"].(string)
	handoff := &rootHandoff{child: externalID, text: text, received: make(chan struct{})}
	a.mu.Lock()
	root := a.sessionID
	a.turnSessionID, a.turnCancelled = root, false
	a.rootHandoff = handoff
	a.mu.Unlock()
	a.autoPromptStarted()
	a.emit(map[string]any{"kind": "status", "status": "working"})
	slog.Info("acp subagent send_to_parent: root turn opening", "session", a.cfg.SessionID, "child_session", externalID, "root_session", root, "with_text", params["text"] != nil)
	type outcome struct {
		delivery agentadapter.SubagentDelivery
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		begun := time.Now()
		var result sendToParentResult
		a.mu.RLock()
		cancelled := a.turnCancelled
		a.mu.RUnlock()
		var err error
		if cancelled {
			err = context.Canceled
		} else {
			err = a.tr.Call(a.ctx, sendToParentMethod, params, &result)
		}
		a.flushAsideUpdates()
		a.mu.Lock()
		a.turnSessionID = ""
		if a.rootHandoff == handoff {
			a.rootHandoff = nil
		}
		a.mu.Unlock()
		a.autoPromptEnded()
		stopServices()
		status := map[string]any{"kind": "status", "status": "idle"}
		if result.Delivery == "turn" {
			status["stopReason"] = result.StopReason
		}
		a.emit(status)
		a.promptGate <- struct{}{}
		if err != nil {
			err = sendToParentError(err)
			slog.Warn("acp subagent send_to_parent failed", "session", a.cfg.SessionID, "child_session", externalID, "elapsed_ms", time.Since(begun).Milliseconds(), "error", err)
		} else {
			slog.Info("acp subagent send_to_parent: root turn ended", "session", a.cfg.SessionID, "child_session", externalID, "delivery", result.Delivery, "stop_reason", result.StopReason, "elapsed_ms", time.Since(begun).Milliseconds())
		}
		done <- outcome{agentadapter.SubagentDelivery{Delivery: result.Delivery, StopReason: result.StopReason}, err}
	}()
	select {
	case out := <-done:
		return out.delivery, out.err
	case <-handoff.received:
		select {
		case out := <-done:
			return out.delivery, out.err
		default:
		}
		return agentadapter.SubagentDelivery{Delivery: "turn"}, nil
	case <-ctx.Done():
		return agentadapter.SubagentDelivery{}, ctx.Err()
	}
}

// noteRootHandoff acknowledges early only once the receiving root transcript
// actually contains the forwarded message. Unrelated output doesn't confirm delivery.
func (a *Adapter) noteRootHandoff(sender, recipient, text string) {
	a.mu.Lock()
	handoff := a.rootHandoff
	if handoff == nil || recipient != a.sessionID || sender != handoff.child || handoff.text != "" && handoff.text != text {
		a.mu.Unlock()
		return
	}
	a.rootHandoff = nil
	a.mu.Unlock()
	slog.Info("acp root received a subagent's message", "session", a.cfg.SessionID, "child_session", sender)
	close(handoff.received)
}

// sendToParentError explains omp's refusal (nothing to send yet,
// `no_result`; an unknown child; a failed delivery) in its own words.
func sendToParentError(err error) error {
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) {
		return fmt.Errorf("send to parent: %s", rpcErr.Message)
	}
	return fmt.Errorf("acp %s: %w", sendToParentMethod, err)
}
