package wsserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/wire"
	"github.com/gorilla/websocket"
)

type connection struct {
	id                      string
	openedAt                time.Time
	queuedBytes             atomic.Int64
	replayBytes             atomic.Int64
	writtenBytes            atomic.Int64
	writtenMessages         atomic.Int64
	frameBytes              atomic.Int64
	frameMessages           atomic.Int64
	framesReplaced          atomic.Int64
	ctx                     context.Context
	cancel                  context.CancelFunc
	browserMu               sync.Mutex
	browserQueue            []clientMessage
	browserReady            chan struct{}
	subscriptionQueue       chan clientMessage
	commandQueue            chan clientMessage
	outDrained              chan struct{}
	priority                chan []byte
	replaySequence          atomic.Uint64
	server                  *Handler
	ws                      *websocket.Conn
	out                     chan []byte
	replayMu                sync.Mutex
	replayQueue             []replayItem
	replayReady             chan struct{}
	frameReady              chan string
	frameMu                 sync.Mutex
	latestFrames            map[string][]byte
	done                    chan struct{}
	closeOnce               sync.Once
	mu                      sync.Mutex
	subs                    map[string]*subscription
	remoteSubs              map[string]struct{}
	audioFocusID            string
	remoteSubscriptionTails map[string]chan struct{}
	peer                    peerInfo
	scope                   string // see Handler.sees; set before run
}

// MaxClientMessageBytes caps one browser→daemon frame. Prompts carry pasted
// text inline (images go over HTTP upload), so this must fit large logs and
// HAR dumps; the UI refuses anything bigger before sending.
//
//ts:export
//ts:name MAX_CLIENT_MESSAGE_BYTES
const MaxClientMessageBytes = 32 << 20

func newConnection(h *Handler, ws *websocket.Conn) *connection {
	ctx, cancel := context.WithCancel(context.Background())
	c := &connection{
		ctx: ctx, cancel: cancel, openedAt: time.Now(), browserReady: make(chan struct{}, 1), subscriptionQueue: make(chan clientMessage, 256), commandQueue: make(chan clientMessage, 256), outDrained: make(chan struct{}, 1), priority: make(chan []byte, 16),
		server: h, ws: ws, replayReady: make(chan struct{}, 1),
		out:        make(chan []byte, h.opts.WriteQueue),
		frameReady: make(chan string, 16), latestFrames: make(map[string][]byte),
		done: make(chan struct{}), subs: map[string]*subscription{}, remoteSubs: map[string]struct{}{},
	}
	c.id = randHex(8)
	return c
}

func (c *connection) run() {
	slog.Info("websocket connected", "connection_id", c.id, "remote_addr", c.peer.remoteAddr, "network", c.peer.network, "forwarded_for", c.peer.forwardedFor, "via_tailscale_serve", c.peer.viaTailscaleServe, "host", c.peer.host, "user_agent", c.peer.userAgent)
	go c.writeLoop()
	go c.browserLoop()
	go c.subscriptionLoop()
	go c.commandLoop()
	c.ws.SetReadLimit(MaxClientMessageBytes)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			c.closeWithReason("read_failed", err)
			break
		}
		var m clientMessage
		if json.Unmarshal(data, &m) != nil {
			c.send(ackMessage{Error: "invalid message"})
			continue
		}
		c.logCommandReceived(m)
		c.dispatch(m)
	}
	c.close()
}

func (c *connection) enqueueSubscription(m clientMessage) {
	select {
	case c.subscriptionQueue <- m:
	case <-c.done:
	default:
		c.commandError(m, errors.New("subscription queue full"))
	}
}

// enqueueCommand hands m to commandLoop. The reader never runs ordinary
// commands itself: one slow command there stops every later frame, pings
// included, and the browser then reports a slow or dead link.
func (c *connection) enqueueCommand(m clientMessage) {
	select {
	case c.commandQueue <- m:
	case <-c.done:
	default:
		slog.Warn("websocket command queue full", "connection_id", c.id, "type", m.T, "session_id", m.SessionID, "queued", len(c.commandQueue))
		c.commandError(m, errors.New("command queue full; wait for pending commands to finish"))
	}
}

// commandLoop runs this connection's ordinary commands one at a time, in the
// order they were received.
func (c *connection) commandLoop() {
	for {
		select {
		case <-c.done:
			return
		case m := <-c.commandQueue:
			if c.ctx.Err() != nil {
				return
			}
			c.handle(m)
		}
	}
}

func (c *connection) subscriptionLoop() {
	for {
		select {
		case <-c.done:
			return
		case m := <-c.subscriptionQueue:
			if c.ctx.Err() != nil {
				return
			}
			c.handle(m)
		}
	}
}

// Browser commands share an ordered worker, so release cannot overtake input,
// while a stalled Chromium operation cannot stop this socket's command reader.
func (c *connection) enqueueBrowser(m clientMessage) {
	c.browserMu.Lock()
	n := len(c.browserQueue)
	if n > 0 && m.T == "browser_input" && m.Event.Kind == "mousemove" && len(m.CorrID) == 0 {
		previous := c.browserQueue[n-1]
		if previous.T == m.T && previous.SessionID == m.SessionID && previous.BrowserID == m.BrowserID && previous.Event.Kind == m.Event.Kind && len(previous.CorrID) == 0 {
			c.browserQueue[n-1] = m
			c.browserMu.Unlock()
			return
		}
	}
	if n >= 128 {
		c.browserMu.Unlock()
		slog.Warn("browser command queue full", "connection_id", c.id, "session_id", m.SessionID, "type", m.T, "queued", n)
		c.commandError(m, errors.New("browser input queue full; wait for pending input to finish"))
		return
	}
	c.browserQueue = append(c.browserQueue, m)
	c.browserMu.Unlock()
	select {
	case c.browserReady <- struct{}{}:
	default:
	}
}

func (c *connection) browserLoop() {
	for {
		select {
		case <-c.done:
			return
		case <-c.browserReady:
		}
		for {
			if c.ctx.Err() != nil {
				return
			}
			c.browserMu.Lock()
			if len(c.browserQueue) == 0 {
				c.browserMu.Unlock()
				break
			}
			m := c.browserQueue[0]
			c.browserQueue[0] = clientMessage{}
			c.browserQueue = c.browserQueue[1:]
			c.browserMu.Unlock()
			c.handle(m)
		}
	}
}

func (c *connection) writeLoop() {
	nextFrame := time.Time{}
	for {
		select {
		case data := <-c.priority:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
			continue
		default:
		}
		// Control/state messages take priority over lossy screencast frames.
		select {
		case data := <-c.out:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
			continue
		default:
		}
		select {
		case data := <-c.priority:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
		case data := <-c.out:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
		case <-c.replayReady:
			if !c.writeReplay() {
				return
			}
		case sessionID := <-c.frameReady:
			// Pace frames according to the previous write's cost. Continue serving
			// control traffic during the cooldown, retaining the latest frame.
			if delay := time.Until(nextFrame); delay > 0 {
				timer := time.NewTimer(delay)
			waitFrame:
				for {
					select {
					case data := <-c.priority:
						c.dequeued(data)
						if !c.write(data) {
							timer.Stop()
							return
						}
					case data := <-c.out:
						c.dequeued(data)
						if !c.write(data) {
							timer.Stop()
							return
						}
					case <-c.replayReady:
						if !c.writeReplay() {
							timer.Stop()
							return
						}
					case <-timer.C:
						break waitFrame
					case <-c.done:
						timer.Stop()
						return
					}
				}
			}
			c.frameMu.Lock()
			data := c.latestFrames[sessionID]
			delete(c.latestFrames, sessionID)
			c.frameMu.Unlock()
			if len(data) > 0 {
				started := time.Now()
				if !c.writeMessage(data, "browser_frame") {
					return
				}
				nextFrame = time.Now().Add(min(time.Second, max(time.Second/15, 2*time.Since(started))))
			}
		case <-c.done:
			return
		}
	}
}

func (c *connection) dequeued(data []byte) {
	c.queuedBytes.Add(-int64(len(data)))
	select {
	case c.outDrained <- struct{}{}:
	default:
	}
}

func (c *connection) write(data []byte) bool {
	return c.writeMessage(data, "control")
}

func (c *connection) writeMessage(data []byte, lane string) bool {
	started := time.Now()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeDeadline(len(data))))
	if err := c.ws.WriteMessage(websocket.TextMessage, data); err != nil {
		slog.Warn("websocket write failed", "connection_id", c.id, "lane", lane, "bytes", len(data), "elapsed_ms", time.Since(started).Milliseconds(), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load(), "error", err)
		c.closeWithReason("write_failed", err)
		return false
	}
	c.writtenBytes.Add(int64(len(data)))
	c.writtenMessages.Add(1)
	if lane == "browser_frame" {
		c.frameBytes.Add(int64(len(data)))
		c.frameMessages.Add(1)
	}
	slog.Debug("websocket message written", "connection_id", c.id, "lane", lane, "bytes", len(data), "elapsed_ms", time.Since(started).Milliseconds(), "queue_bytes", c.queuedBytes.Load())
	if time.Since(started) >= 250*time.Millisecond {
		slog.Warn("websocket slow write", "connection_id", c.id, "lane", lane, "bytes", len(data), "elapsed_ms", time.Since(started).Milliseconds(), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load())
	}
	return true
}

// writeDeadline allows 5s plus 1s per 128 KiB, so a large message on a slow
// link (e.g. a tailnet) is not mistaken for a dead peer.
func writeDeadline(bytes int) time.Duration {
	return 5*time.Second + time.Duration(bytes/(128<<10))*time.Second
}

func (c *connection) close() {
	c.closeWithReason("closed", nil)
}

func (c *connection) closeWithReason(reason string, cause error) {
	c.closeOnce.Do(func() {
		close(c.done)
		if c.cancel != nil {
			c.cancel()
		}
		// Closing the transport must not wait for Chromium cleanup.
		if c.ws != nil {
			_ = c.ws.Close()
		}
		slog.Info("websocket closed", "connection_id", c.id, "reason", reason, "error", cause, "duration_ms", time.Since(c.openedAt).Milliseconds(), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load(), "written_messages", c.writtenMessages.Load(), "written_bytes", c.writtenBytes.Load(), "frame_messages", c.frameMessages.Load(), "frame_bytes", c.frameBytes.Load(), "frames_replaced", c.framesReplaced.Load())
		c.mu.Lock()
		focused := c.audioFocusID
		c.audioFocusID = ""
		subs := c.subs
		c.subs = map[string]*subscription{}
		c.mu.Unlock()
		go func() {
			for _, s := range subs {
				s.stop()
			}
			if focused != "" {
				_ = c.server.opts.Registry.SetAudioFocus(focused, fmt.Sprintf("%p", c), false)
			}
		}()
	})
}

// send sends a message that the UI's generated types describe.
func (c *connection) send(value wire.Message) bool { return c.queue(encodeMessage(value)) }

// sendHost sends a message that only other hosts read or that one wrote.
func (c *connection) sendHost(value hostMessage) bool { return c.queue(value.encode()) }

// queue hands an encoded message to writeLoop; nil is one that failed to encode.
func (c *connection) queue(data []byte) bool {
	if data == nil {
		return false
	}
	c.queuedBytes.Add(int64(len(data)))
	select {
	case c.out <- data:
		return true
	case <-c.done:
		c.queuedBytes.Add(-int64(len(data)))
		return false
	default:
		c.queuedBytes.Add(-int64(len(data)))
		slog.Warn("websocket outbound queue full", "connection_id", c.id, "message_bytes", len(data), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load())
		c.closeWithReason("queue_full", nil)
		return false
	}
}

func (c *connection) sendFrame(frame browserFrameMessage) bool {
	return c.queueFrame(frame.SessionID, encodeMessage(frame))
}

// queueFrame retains at most one unsent frame per agent. Screencast frames are
// snapshots, so delivering stale intermediate frames only increases latency.
func (c *connection) queueFrame(sessionID string, data []byte) bool {
	if data == nil {
		return false
	}
	c.frameMu.Lock()
	_, alreadyPending := c.latestFrames[sessionID]
	c.latestFrames[sessionID] = data
	c.frameMu.Unlock()
	if alreadyPending {
		c.framesReplaced.Add(1)
		return true
	}
	select {
	case c.frameReady <- sessionID:
		return true
	case <-c.done:
		return false
	default:
		// Only subscribed browser panes enqueue frames, but avoid ever blocking
		// the CDP reader if that invariant changes.
		c.frameMu.Lock()
		delete(c.latestFrames, sessionID)
		c.frameMu.Unlock()
		return false
	}
}

func (c *connection) commandAck(m clientMessage, sessionID string) {
	c.send(ackMessage{reply: replyTo(m), SessionID: &sessionID})
}

func (c *connection) commandError(m clientMessage, err error) {
	ack := ackMessage{reply: replyTo(m), Error: err.Error()}
	if m.T == "list_paddlers" || strings.HasPrefix(m.T, "paddler_") {
		ack.OK = ptr(false)
	}
	if m.SessionID != "" {
		ack.SessionID = &m.SessionID
	}
	c.send(ack)
}

func (c *connection) requireSession(m clientMessage) (*session.Session, bool) {
	sess := c.server.opts.Registry.Get(m.SessionID)
	if sess == nil {
		c.commandError(m, errors.New("no such agent: "+m.SessionID))
		return nil, false
	}
	return sess, true
}
