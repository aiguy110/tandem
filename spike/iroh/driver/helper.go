package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

//go:embed bin/tandem-iroh
var helperBinary []byte

type helper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	dir    string
	accept net.Listener
	conns  chan net.Conn
	done   chan struct{}
	once   sync.Once
}

// helperFile puts the embedded binary in an anonymous file: nothing on disk to update,
// clean up or tamper with.
func helperFile() (*os.File, error) {
	fd, err := unix.MemfdCreate("tandem-iroh", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "tandem-iroh")
	if _, err := f.Write(helperBinary); err != nil {
		f.Close()
		return nil, err
	}
	seals := unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func startHelper(ctx context.Context, cfg Config) (Transport, error) {
	bin, err := helperFile()
	if err != nil {
		return nil, err
	}
	defer bin.Close()
	dir, err := os.MkdirTemp("", "tandem-iroh-") // 0700, so only this user reaches the sockets
	if err != nil {
		return nil, err
	}
	h := &helper{dir: dir, conns: make(chan net.Conn), done: make(chan struct{})}
	if h.accept, err = net.Listen("unix", filepath.Join(dir, "accept")); err != nil {
		return nil, err
	}
	h.cmd = exec.Command("/proc/self/fd/3")
	h.cmd.Args = []string{"tandem-iroh"}
	h.cmd.ExtraFiles = []*os.File{bin}
	h.cmd.Stderr = os.Stderr
	h.stdin, _ = h.cmd.StdinPipe()
	stdout, _ := h.cmd.StdoutPipe()
	if err := h.cmd.Start(); err != nil {
		return nil, err
	}
	type wire struct {
		Config
		Dial   string `json:"dial_socket"`
		Accept string `json:"accept_socket"`
	}
	line, _ := json.Marshal(wire{cfg, filepath.Join(dir, "dial"), filepath.Join(dir, "accept")})
	if _, err := h.stdin.Write(append(line, '\n')); err != nil {
		return nil, err
	}
	ready := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		var once sync.Once
		for sc.Scan() {
			var e struct {
				Event string
				Addr  Address
			}
			var raw map[string]interface{}
			json.Unmarshal(sc.Bytes(), &e)
			json.Unmarshal(sc.Bytes(), &raw)
			cfg.OnEvent(raw)
			if e.Event == "ready" || e.Event == "address" {
				cfg.OnAddress(e.Addr)
			}
			if e.Event == "ready" {
				once.Do(func() { close(ready) })
			}
		}
		h.cmd.Wait()
		close(h.done)
	}()
	go h.acceptLoop()
	select {
	case <-ready:
		return h, nil
	case <-h.done:
		return nil, errors.New("helper exited before it was ready")
	case <-ctx.Done():
		h.Close()
		return nil, ctx.Err()
	}
}

// readHeader reads one JSON line a byte at a time, leaving the stream bytes after it unread.
func readHeader(c net.Conn, v interface{}) error {
	c.SetReadDeadline(time.Now().Add(25 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	var line []byte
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

func (h *helper) acceptLoop() {
	for {
		c, err := h.accept.Accept()
		if err != nil {
			return
		}
		go func() {
			var hd struct{ Peer, ALPN string }
			if readHeader(c, &hd) != nil {
				c.Close()
				return
			}
			select {
			case h.conns <- Stream{c, hd.Peer, hd.ALPN}:
			case <-h.done:
				c.Close()
			}
		}()
	}
}

func (h *helper) Dial(ctx context.Context, addr Address, alpn string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(h.dir, "dial"))
	if err != nil {
		return nil, err
	}
	req, _ := json.Marshal(map[string]interface{}{"addr": addr, "alpn": alpn})
	if _, err := c.Write(append(req, '\n')); err != nil {
		c.Close()
		return nil, err
	}
	var resp struct{ Error string }
	if err := readHeader(c, &resp); err != nil {
		c.Close()
		return nil, err
	}
	if resp.Error != "" {
		c.Close()
		return nil, fmt.Errorf("iroh dial: %s", resp.Error)
	}
	return c, nil
}

func (h *helper) Accept() (net.Conn, error) {
	select {
	case c := <-h.conns:
		return c, nil
	case <-h.done:
		return nil, net.ErrClosed
	}
}

func (h *helper) Close() error {
	h.once.Do(func() {
		h.stdin.Close()
		h.accept.Close()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			h.cmd.Process.Kill()
		}
		os.RemoveAll(h.dir)
	})
	return nil
}

func (h *helper) Addr() net.Addr { return h.accept.Addr() }
