package iroh

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// helper is one run of the Rust process. The protocol is described at the top
// of iroh-helper/src/main.rs.
type helper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	dir    string
	accept net.Listener
	done   chan struct{} // closed when the process has exited
}

func startHelper(ctx context.Context, t *Transport) (_ *helper, err error) {
	dir, err := os.MkdirTemp("", "tandem-iroh-") // 0700: only this user reaches the sockets
	if err != nil {
		return nil, err
	}
	h := &helper{dir: dir, done: make(chan struct{})}
	started := false
	defer func() {
		if err == nil {
			return
		}
		if started {
			h.close()
			return
		}
		if h.accept != nil {
			h.accept.Close()
		}
		os.RemoveAll(dir)
	}()
	if h.accept, err = net.Listen("unix", filepath.Join(dir, "accept")); err != nil {
		return nil, err
	}
	cmd, release, err := helperCommand()
	if err != nil {
		return nil, err
	}
	defer release()
	h.cmd = cmd
	cmd.Env = []string{} // the daemon's environment holds credentials
	if v := os.Getenv("RUST_LOG"); v != "" {
		cmd.Env = append(cmd.Env, "RUST_LOG="+v)
	}
	if h.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the Iroh helper: %w", err)
	}
	started = true
	ready := make(chan struct{})
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			slog.Warn("Iroh helper", "output", sc.Text())
		}
		io.Copy(io.Discard, stderr)
	}()
	go func() {
		h.readEvents(stdout, t, ready)
		<-logged
		if err := cmd.Wait(); err != nil {
			slog.Warn("Iroh helper exited", "error", err)
		}
		close(h.done)
	}()
	public, custom := t.relays()
	line, err := json.Marshal(map[string]any{
		"secret_key": hex.EncodeToString(t.cfg.SecretKey), "alpns": t.cfg.ALPNs,
		"public_relays": public, "relays": append([]string{}, custom...),
		"dial_socket": filepath.Join(dir, "dial"), "accept_socket": filepath.Join(dir, "accept"),
	})
	if err != nil {
		return nil, err
	}
	if _, err := h.stdin.Write(append(line, '\n')); err != nil {
		return nil, err
	}
	go h.acceptLoop(t.streams)
	select {
	case <-ready:
		return h, nil
	case <-h.done:
		return nil, errors.New("the Iroh helper exited before it was ready")
	case <-time.After(20 * time.Second):
		return nil, errors.New("the Iroh helper did not get ready")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *helper) readEvents(r io.Reader, t *Transport, ready chan struct{}) {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var e struct {
			Event     string
			Addr      Address
			URL       string
			Connected bool
			Error     string
			Peer      string
			Conn      uint64
			Kind      string
			RTT       int64 `json:"rtt_us"`
			Reason    string
		}
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			slog.Warn("Iroh helper sent an unreadable event", "error", err)
			continue
		}
		switch e.Event {
		case "ready", "address":
			t.setAddress(e.Addr)
			if ready != nil {
				close(ready)
				ready = nil
			}
		case "relay":
			slog.Info("Iroh relay", "url", e.URL, "connected", e.Connected, "error", e.Error)
		case "path":
			slog.Info("Iroh path", "peer", e.Peer, "conn", e.Conn, "kind", e.Kind, "rtt_us", e.RTT)
			kind := PathDirect
			if e.Kind == "relay" {
				kind = PathRelayed
			}
			t.setPath(e.Peer, e.Conn, kind)
		case "closed":
			slog.Info("Iroh connection closed", "peer", e.Peer, "conn", e.Conn, "reason", e.Reason)
			t.setPath(e.Peer, e.Conn, "")
		}
	}
	if err := sc.Err(); err != nil {
		slog.Warn("Iroh helper events ended", "error", err)
		io.Copy(io.Discard, r)
	}
}

// readHeader reads one JSON line a byte at a time, leaving the stream bytes
// after it unread.
func readHeader(c net.Conn, deadline time.Time, v any) error {
	c.SetReadDeadline(deadline)
	defer c.SetReadDeadline(time.Time{})
	line := make([]byte, 0, 256)
	b := make([]byte, 1)
	for len(line) < 4096 {
		if _, err := io.ReadFull(c, b); err != nil {
			return err
		}
		if b[0] == '\n' {
			return json.Unmarshal(line, v)
		}
		line = append(line, b[0])
	}
	return errors.New("header too long")
}

func (h *helper) acceptLoop(streams chan<- Stream) {
	for {
		c, err := h.accept.Accept()
		if err != nil {
			return
		}
		go func() {
			var hd struct{ Peer, ALPN string }
			if err := readHeader(c, time.Now().Add(10*time.Second), &hd); err != nil {
				slog.Warn("Iroh stream dropped", "error", err)
				c.Close()
				return
			}
			select {
			case streams <- Stream{Conn: c, Peer: hd.Peer, ALPN: hd.ALPN}:
			case <-h.done:
				c.Close()
			}
		}()
	}
}

func (h *helper) dial(ctx context.Context, addr Address, alpn string) (net.Conn, error) {
	// The helper itself gives up after 20 s.
	c, _, err := h.request(ctx, map[string]any{"addr": addr, "alpn": alpn}, 25*time.Second)
	if err != nil {
		return nil, fmt.Errorf("reach the peer over Iroh: %w", err)
	}
	return c, nil
}

// reply is the helper's answer to a request on its dial socket.
type reply struct {
	Error   string
	Nodes   int
	Payload string
}

// request opens a connection to the dial socket with req and reads the answer.
func (h *helper) request(ctx context.Context, req any, wait time.Duration) (net.Conn, reply, error) {
	var resp reply
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(h.dir, "dial"))
	if err != nil {
		return nil, resp, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	err = func() error {
		line, err := json.Marshal(req)
		if err != nil {
			return err
		}
		if _, err := c.Write(append(line, '\n')); err != nil {
			return err
		}
		if err := readHeader(c, time.Now().Add(wait), &resp); err != nil {
			return err
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		return nil
	}()
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		c.Close()
		return nil, resp, err
	}
	return c, resp, nil
}

// dht runs one DHT operation; the helper's own limits are 30 s for a put and
// 15 s for a get.
func (h *helper) dht(ctx context.Context, op string, key, payload []byte) (reply, error) {
	c, resp, err := h.request(ctx, map[string]string{"dht": op, "key": hex.EncodeToString(key), "payload": hex.EncodeToString(payload)}, 35*time.Second)
	if err != nil {
		return resp, fmt.Errorf("DHT %s: %w", op, err)
	}
	return resp, c.Close()
}

// close stops the process: closing stdin asks it to leave the network cleanly.
func (h *helper) close() {
	h.stdin.Close()
	h.accept.Close()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		slog.Warn("Iroh helper did not stop; killing it")
		h.cmd.Process.Kill()
		<-h.done
	}
	os.RemoveAll(h.dir)
}
