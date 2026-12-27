package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	minCaptureBytes    = 8
	captureCopyTimeout = 10 * time.Second
)

// captureScript finds the one element matching selector in the tab's
// same-origin frames and open shadow roots. "probe" only checks it, "read"
// returns its value or text, and "copy" clicks it and returns what the page
// then copies, without touching the real clipboard. Reading runs in an
// isolated world; copying has to run in the page's own world to replace the
// clipboard functions the page calls.
const captureScript = `(function(origin, selector, action, timeoutMs) {
  const roots = [], windows = [];
  const walk = root => {
    roots.push(root);
    if (root.defaultView) windows.push(root.defaultView);
    for (const el of root.querySelectorAll('*')) {
      if (el.shadowRoot) walk(el.shadowRoot);
      if (el.tagName === 'IFRAME' || el.tagName === 'FRAME') {
        let inner = null;
        try { inner = el.contentDocument; } catch (e) {}
        if (inner) walk(inner);
      }
    }
  };
  walk(document);
  let found = [];
  try { for (const root of roots) found.push(...root.querySelectorAll(selector)); }
  catch (e) { return {status: 'bad_selector'}; }
  const originOf = el => el.ownerDocument.defaultView ? el.ownerDocument.defaultView.location.origin : '';
  const elsewhere = found.find(el => originOf(el) !== origin);
  found = found.filter(el => originOf(el) === origin);
  if (!found.length) return elsewhere ? {status: 'wrong_origin', origin: originOf(elsewhere)} : {status: 'not_found', origin: location.origin};
  if (found.length > 1) return {status: 'ambiguous', count: found.length};
  const el = found[0];
  if (action === 'probe') return {status: 'ok', active: document.visibilityState === 'visible' && document.hasFocus()};
  if (action === 'read') {
    const field = el.tagName === 'INPUT' || el.tagName === 'TEXTAREA';
    return {status: 'ok', value: field ? el.value : el.textContent.trim()};
  }
  if (el.disabled) return {status: 'disabled'};
  return new Promise(resolve => {
    const restore = [];
    const finish = result => { while (restore.length) restore.pop()(); resolve(result); };
    const copied = text => { if (text) finish({status: 'ok', value: String(text)}); };
    const replace = (object, name, value) => {
      const old = Object.getOwnPropertyDescriptor(object, name);
      if (!old) return;
      Object.defineProperty(object, name, {configurable: true, writable: true, value});
      restore.push(() => Object.defineProperty(object, name, old));
    };
    for (const win of windows) {
      if (win.Clipboard) {
        replace(win.Clipboard.prototype, 'writeText', text => { copied(text); return Promise.resolve(); });
        replace(win.Clipboard.prototype, 'write', async items => {
          for (const item of items) if (item.types.includes('text/plain')) copied(await (await item.getType('text/plain')).text());
        });
      }
      const exec = win.Document.prototype.execCommand;
      replace(win.Document.prototype, 'execCommand', function(command, ...rest) {
        if (String(command).toLowerCase() !== 'copy') return exec.call(this, command, ...rest);
        const active = this.activeElement;
        let selected = '';
        if (active && (active.tagName === 'INPUT' || active.tagName === 'TEXTAREA')) {
          selected = active.selectionStart === null ? active.value : active.value.slice(active.selectionStart, active.selectionEnd);
        }
        selected = selected || String(this.getSelection() || '');
        const data = new win.DataTransfer();
        const event = new win.ClipboardEvent('copy', {clipboardData: data, bubbles: true, cancelable: true});
        (active || this).dispatchEvent(event);
        copied(event.defaultPrevented ? data.getData('text/plain') : selected);
        return true;
      });
    }
    setTimeout(() => finish({status: 'nothing_copied'}), timeoutMs);
    el.click();
  });
})`

type captureResult struct {
	Status string `json:"status"`
	Origin string `json:"origin"`
	Count  int    `json:"count"`
	Active bool   `json:"active"`
	Value  string `json:"value"`
}

// CaptureRequest names one element on a page and how to take its value.
type CaptureRequest struct {
	Origin   string
	Selector string
	// Copy clicks the element and takes what the page copies, instead of
	// reading the element.
	Copy bool
	// Probe only checks that the element can be captured.
	Probe bool
}

// Capture takes a value from the page over the daemon's own CDP connection,
// so it never passes through the agent.
func (b *Broker) Capture(ctx context.Context, id string, in CaptureRequest) ([]byte, error) {
	if !b.IsProvisioned(id) {
		return nil, errors.New("the browser is not running; open the page first")
	}
	if b.Owner(id) == ControlUser {
		return nil, errors.New("the human holds browser control; wait until they hand it back")
	}
	shared, err := b.SharedBrowser(ctx, id)
	if err != nil {
		return nil, err
	}
	return shared.capture(ctx, in)
}

func (s *SharedBrowser) capture(ctx context.Context, in CaptureRequest) ([]byte, error) {
	conn, pages, detach, err := s.isolatedPages(ctx)
	if err != nil {
		return nil, err
	}
	defer detach()
	expression := func(action string) (string, error) {
		args, err := json.Marshal([]any{in.Origin, in.Selector, action, captureCopyTimeout.Milliseconds()})
		return captureScript + "(..." + string(args) + ")", err
	}
	probe, err := expression("probe")
	if err != nil {
		return nil, err
	}
	var ready, active []isolatedPage
	var refused []captureResult
	for _, page := range pages {
		var result captureResult
		if err := s.evalVault(ctx, conn, page.session, map[string]any{"expression": probe, "contextId": page.contextID}, &result); err != nil {
			continue
		}
		if result.Status != "ok" {
			refused = append(refused, result)
			continue
		}
		ready = append(ready, page)
		if result.Active {
			active = append(active, page)
		}
	}
	if len(ready) > 1 {
		ready = active
		if len(ready) != 1 {
			return nil, errors.New("capture refused: several tabs have a matching element; close the extra tabs and retry")
		}
	}
	if len(ready) == 0 {
		return nil, captureRefusal(in, refused)
	}
	if in.Probe {
		return nil, nil
	}
	page := ready[0]
	action, params := "read", map[string]any{"contextId": page.contextID}
	if in.Copy {
		action, params = "copy", map[string]any{"awaitPromise": true, "userGesture": true}
	}
	if params["expression"], err = expression(action); err != nil {
		return nil, err
	}
	var result captureResult
	if err := s.evalVault(ctx, conn, page.session, params, &result); err != nil {
		slog.Warn("vault capture failed", "session_id", s.ownerID, "target_id", page.targetID, "origin", in.Origin, "copy", in.Copy, "error", err)
		return nil, err
	}
	if result.Status != "ok" {
		return nil, captureRefusal(in, []captureResult{result})
	}
	if len(result.Value) < minCaptureBytes {
		return nil, fmt.Errorf("capture refused: the value is only %d bytes, so this is probably the wrong element (minimum %d)", len(result.Value), minCaptureBytes)
	}
	if strings.Trim(result.Value, "\u2022\u25cf\u00b7\u2219\u2217* ") == "" {
		return nil, errors.New("capture refused: the page is showing a mask instead of the value; capture its Copy button with copy=true")
	}
	slog.Info("vault capture took a value from the page", "session_id", s.ownerID, "target_id", page.targetID, "origin", in.Origin, "copy", in.Copy, "bytes", len(result.Value))
	return []byte(result.Value), nil
}

func captureRefusal(in CaptureRequest, refused []captureResult) error {
	for _, status := range []string{"bad_selector", "disabled", "nothing_copied", "ambiguous", "wrong_origin"} {
		for _, r := range refused {
			if r.Status != status {
				continue
			}
			switch status {
			case "bad_selector":
				return errors.New("capture refused: selector is not a valid CSS selector")
			case "disabled":
				return errors.New("capture refused: the element is disabled")
			case "nothing_copied":
				return errors.New("the click did not copy any text; check that the selector is the page's Copy button")
			case "ambiguous":
				return fmt.Errorf("capture refused: the selector matches %d elements; it must match exactly one", r.Count)
			case "wrong_origin":
				return errors.New("capture refused: the element belongs to " + r.Origin + ", not " + in.Origin)
			}
		}
	}
	return errors.New("capture refused: no open tab has an element matching the selector on " + in.Origin + " (elements inside cross-origin frames are not reachable)")
}
