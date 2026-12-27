package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gorilla/websocket"
)

// fillScript runs in an isolated world so page scripts cannot fake the
// focused element or its origin. With value null it only probes.
const fillScript = `(function(origin, requirePassword, value) {
  let doc = document, el = doc.activeElement;
  while (el && (el.tagName === 'IFRAME' || el.tagName === 'FRAME')) {
    let inner = null;
    try { inner = el.contentDocument; } catch (e) {}
    if (!inner) return {status: 'cross_origin_frame'};
    doc = inner; el = doc.activeElement;
  }
  while (el && el.shadowRoot && el.shadowRoot.activeElement) el = el.shadowRoot.activeElement;
  if (!el || el === doc.body || el === doc.documentElement) return {status: 'no_focus'};
  const win = doc.defaultView;
  const actual = win ? win.location.origin : '';
  if (actual !== origin) return {status: 'wrong_origin', origin: actual};
  if (!(el instanceof win.HTMLInputElement)) return {status: 'not_input', tag: el.tagName.toLowerCase()};
  const type = (el.getAttribute('type') || 'text').toLowerCase();
  const allowed = requirePassword ? ['password'] : ['text', 'email', 'tel', 'number', 'password', 'search', 'url'];
  if (!allowed.includes(type)) return {status: 'wrong_type', type};
  if (el.disabled || el.readOnly) return {status: 'read_only'};
  if (value === null) return {status: 'ok', active: document.visibilityState === 'visible' && document.hasFocus()};
  win.Object.getOwnPropertyDescriptor(win.HTMLInputElement.prototype, 'value').set.call(el, value);
  el.dispatchEvent(new win.Event('input', {bubbles: true}));
  el.dispatchEvent(new win.Event('change', {bubbles: true}));
  return {status: 'filled'};
})`

type fillResult struct {
	Status string `json:"status"`
	Origin string `json:"origin"`
	Tag    string `json:"tag"`
	Type   string `json:"type"`
	Active bool   `json:"active"`
}

// FillFocused types value into the element focused in one of the browser's
// tabs. It refuses unless that element is an enabled text-like input (a
// password input when requirePassword) in a frame whose origin is exactly
// origin, reached from the tab through same-origin frames only. The value
// travels over the daemon's own CDP connection, never through the agent.
func (b *Broker) FillFocused(ctx context.Context, id, origin string, requirePassword bool, value []byte) error {
	if !b.IsProvisioned(id) {
		return errors.New("the browser is not running; open the login page first")
	}
	if b.Owner(id) == ControlUser {
		return errors.New("the human holds browser control; wait until they hand it back")
	}
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return err
	}
	return shared.fillFocused(ctx, origin, requirePassword, string(value))
}

// isolatedPage is one tab with an isolated world in its main frame.
type isolatedPage struct {
	targetID, session string
	contextID         int
}

type fillCandidate struct {
	isolatedPage
	result fillResult
}

// isolatedPages attaches to every tab that can be scripted. The caller must
// call detach when done.
func (s *SharedBrowser) isolatedPages(ctx context.Context) (conn *websocket.Conn, pages []isolatedPage, detach func(), err error) {
	s.mu.Lock()
	conn = s.conn
	s.mu.Unlock()
	targets, err := s.pageTargets(ctx, conn)
	if err != nil {
		return nil, nil, nil, err
	}
	var attached []string
	detach = func() {
		for _, session := range attached {
			_ = s.callOn(context.WithoutCancel(ctx), conn, "", "Target.detachFromTarget", map[string]any{"sessionId": session}, nil)
		}
	}
	for _, target := range targets {
		var att struct {
			SessionID string `json:"sessionId"`
		}
		if err := s.callOn(ctx, conn, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &att); err != nil || att.SessionID == "" {
			slog.Debug("vault browser access: attach failed", "session_id", s.ownerID, "target_id", target.TargetID, "error", err)
			continue
		}
		attached = append(attached, att.SessionID)
		var tree struct {
			FrameTree struct {
				Frame struct {
					ID string `json:"id"`
				} `json:"frame"`
			} `json:"frameTree"`
		}
		if err := s.callOn(ctx, conn, att.SessionID, "Page.getFrameTree", map[string]any{}, &tree); err != nil {
			continue
		}
		var world struct {
			ExecutionContextID int `json:"executionContextId"`
		}
		if err := s.callOn(ctx, conn, att.SessionID, "Page.createIsolatedWorld", map[string]any{"frameId": tree.FrameTree.Frame.ID, "worldName": "tandem-vault"}, &world); err != nil {
			continue
		}
		pages = append(pages, isolatedPage{targetID: target.TargetID, session: att.SessionID, contextID: world.ExecutionContextID})
	}
	return conn, pages, detach, nil
}

func (s *SharedBrowser) fillFocused(ctx context.Context, origin string, requirePassword bool, value string) error {
	conn, pages, detach, err := s.isolatedPages(ctx)
	if err != nil {
		return err
	}
	defer detach()
	var ready, refused []fillCandidate
	for _, page := range pages {
		c := fillCandidate{isolatedPage: page}
		if err := s.evalFill(ctx, conn, c, origin, requirePassword, nil, &c.result); err != nil {
			continue
		}
		if c.result.Status == "ok" {
			ready = append(ready, c)
		} else {
			refused = append(refused, c)
		}
	}
	if len(ready) > 1 {
		active := ready[:0:0]
		for _, c := range ready {
			if c.result.Active {
				active = append(active, c)
			}
		}
		ready = active
	}
	if len(ready) != 1 {
		if len(ready) > 1 {
			return errors.New("matching login fields are focused in several tabs; close the extra tabs and retry")
		}
		return fillRefusal(origin, requirePassword, refused)
	}
	var result fillResult
	if err := s.evalFill(ctx, conn, ready[0], origin, requirePassword, &value, &result); err != nil {
		return err
	}
	if result.Status != "filled" {
		return fillRefusal(origin, requirePassword, []fillCandidate{{result: result}})
	}
	slog.Info("vault fill typed into focused field", "session_id", s.ownerID, "target_id", ready[0].targetID, "origin", origin)
	return nil
}

func (s *SharedBrowser) evalFill(ctx context.Context, conn *websocket.Conn, c fillCandidate, origin string, requirePassword bool, value *string, out *fillResult) error {
	args, err := json.Marshal([]any{origin, requirePassword, value})
	if err != nil {
		return err
	}
	return s.evalVault(ctx, conn, c.session, map[string]any{"expression": fillScript + "(..." + string(args) + ")", "contextId": c.contextID}, out)
}

// evalVault evaluates one of the vault scripts and decodes its result.
func (s *SharedBrowser) evalVault(ctx context.Context, conn *websocket.Conn, session string, params map[string]any, out any) error {
	params["returnByValue"] = true
	var evaluated struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := s.callOn(ctx, conn, session, "Runtime.evaluate", params, &evaluated); err != nil {
		return err
	}
	if evaluated.ExceptionDetails != nil {
		return fmt.Errorf("page script failed: %s", evaluated.ExceptionDetails.Text)
	}
	return json.Unmarshal(evaluated.Result.Value, out)
}

func fillRefusal(origin string, requirePassword bool, refused []fillCandidate) error {
	reasons := map[string]string{}
	for _, c := range refused {
		r := c.result
		switch r.Status {
		case "cross_origin_frame":
			reasons[r.Status] = "the focused field is inside a cross-origin frame, which vault fill does not reach"
		case "wrong_origin":
			reasons[r.Status] = "the focused field belongs to " + r.Origin + ", not the granted origin " + origin
		case "not_input":
			reasons[r.Status] = "the focused element is a <" + r.Tag + ">, not an <input>"
		case "wrong_type":
			if requirePassword {
				reasons[r.Status] = "passwords fill only into type=password inputs; the focused input is type=" + r.Type
			} else {
				reasons[r.Status] = "the focused input has type=" + r.Type
			}
		case "read_only":
			reasons[r.Status] = "the focused input is disabled or read-only"
		}
	}
	for _, status := range []string{"wrong_origin", "cross_origin_frame", "wrong_type", "not_input", "read_only"} {
		if reason := reasons[status]; reason != "" {
			return errors.New("vault fill refused: " + reason)
		}
	}
	return errors.New("vault fill refused: no tab has a focused input on " + origin + "; click the field first (browser_click), then retry")
}
