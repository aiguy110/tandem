package browser

import (
	"errors"
	"log/slog"
	"time"
)

// AddDisplayListener streams frames of the browser's whole private display
// to callback until the returned function is called. Frames arrive only while
// the browser runs on a display (see BrowserState.DisplayAvailable); a
// relaunch onto a new display is followed automatically.
func (b *Broker) AddDisplayListener(id string, callback func(ScreencastFrame)) func() {
	a := b.record(id)
	a.mu.Lock()
	a.nextListener++
	listenerID := a.nextListener
	a.displayListeners[listenerID] = callback
	var latest *ScreencastFrame
	if a.xdisplay != nil {
		latest = a.xdisplay.latest()
	}
	if a.displayStop == nil {
		a.displayStop = make(chan struct{})
		go b.runDisplay(id, a, a.displayStop)
	}
	a.mu.Unlock()
	if latest != nil {
		callback(*latest)
	}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.displayListeners, listenerID)
		if len(a.displayListeners) == 0 && a.displayStop != nil {
			close(a.displayStop)
			a.displayStop = nil
		}
	}
}

// runDisplay captures the display until stop closes, sending each changed
// frame to the listeners.
func (b *Broker) runDisplay(id string, a *agentBrowser, stop chan struct{}) {
	slog.Info("browser display view started", "browser_key", id)
	defer slog.Info("browser display view stopped", "browser_key", id)
	ticker := time.NewTicker(displayFrameInterval)
	defer ticker.Stop()
	var lastErr string
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		xd, err := b.displayConn(id, a)
		var frame *ScreencastFrame
		if err == nil {
			frame, err = xd.capture()
			if err != nil {
				dropDisplayConn(a, xd)
			}
		}
		if err != nil {
			// A browser that is stopped or relaunching has no display for a
			// while; log each distinct failure once.
			if msg := err.Error(); msg != lastErr {
				lastErr = msg
				if !errors.Is(err, errNoDisplay) {
					slog.Warn("browser display capture failed", "browser_key", id, "error", err)
				}
			}
			continue
		}
		lastErr = ""
		if frame == nil {
			continue
		}
		a.mu.Lock()
		callbacks := make([]func(ScreencastFrame), 0, len(a.displayListeners))
		for _, callback := range a.displayListeners {
			callbacks = append(callbacks, callback)
		}
		a.mu.Unlock()
		for _, callback := range callbacks {
			callback(*frame)
		}
	}
}

var errNoDisplay = errors.New("browser has no private display")

// displayConn returns the connection to the browser's current display,
// dialing it when the browser started on a new one.
func (b *Broker) displayConn(id string, a *agentBrowser) (*xDisplay, error) {
	dd, ok := b.driver.(displayDriver)
	if !ok {
		return nil, errNoDisplay
	}
	display, cookie, ok := dd.Display(id)
	if !ok {
		return nil, errNoDisplay
	}
	a.mu.Lock()
	current := a.xdisplay
	a.mu.Unlock()
	if current.serves(display, cookie) {
		return current, nil
	}
	xd, err := dialXDisplay(display, cookie)
	if err != nil {
		return nil, err
	}
	slog.Info("browser display connected", "browser_key", id, "display", display)
	a.mu.Lock()
	stale := a.xdisplay
	if stale.serves(display, cookie) {
		// Another caller dialed concurrently; keep the first connection.
		a.mu.Unlock()
		xd.Close()
		return stale, nil
	}
	a.xdisplay = xd
	a.mu.Unlock()
	if stale != nil {
		stale.Close()
	}
	return xd, nil
}

// dropDisplayConn discards a connection that failed so the next use redials.
func dropDisplayConn(a *agentBrowser, xd *xDisplay) {
	a.mu.Lock()
	if a.xdisplay == xd {
		a.xdisplay = nil
	} else {
		xd = nil
	}
	a.mu.Unlock()
	if xd != nil {
		xd.Close()
	}
}
