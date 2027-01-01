package wsserver

import (
	"context"
	"encoding/base64"
	"errors"
	"time"
)

var terminalCommands = commands{
	"input":          {run: (*connection).terminalInput},
	"resize":         {run: (*connection).terminalResize},
	"enter_terminal": {run: (*connection).enterTerminal},
	"leave_terminal": {run: (*connection).leaveTerminal},
	"shell_open":     {run: (*connection).shellOpen},
	"shell_input":    {run: (*connection).shellInput},
	"shell_resize":   {run: (*connection).shellResize},
	"shell_close":    {run: (*connection).shellClose},
	// May wake a hibernated agent, like restart_harness.
	"auth_terminal": {run: (*connection).authTerminal, lane: laneOwn, remoteTimeout: within(10 * time.Minute)},
}

type terminalFields struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
	// MethodID names an ACP terminal sign-in method (auth_terminal).
	MethodID       string `json:"methodId,omitempty"`
	InterruptFirst bool   `json:"interrupt"`
}

//wire:command input shell_input
type terminalInputCommand struct {
	SessionID string `json:"sessionId"`
	BytesB64  string `json:"bytesB64"`
	anyCommand
}

//wire:command resize shell_open shell_resize
type terminalSizeCommand struct {
	SessionID string `json:"sessionId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	anyCommand
}

//wire:command enter_terminal
type enterTerminalCommand struct {
	SessionID      string `json:"sessionId"`
	InterruptFirst bool   `json:"interrupt,omitempty"`
	anyCommand
}

// Runs the agent's terminal sign-in method in the Terminal tab (ACP auth).
//
//wire:command auth_terminal
type authTerminalCommand struct {
	SessionID string `json:"sessionId"`
	MethodID  string `json:"methodId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	anyCommand
}

func (c *connection) terminalInput(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	data, err := base64.StdEncoding.DecodeString(m.BytesB64)
	if err != nil {
		c.commandError(m, errors.New("invalid base64 input"))
		return
	}
	if err := sess.SendInput(data); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) terminalResize(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if m.Cols < 1 || m.Cols > 65535 || m.Rows < 1 || m.Rows > 65535 {
		c.commandError(m, errors.New("invalid terminal size"))
		return
	}
	if err := sess.Resize(uint16(m.Cols), uint16(m.Rows)); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) enterTerminal(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		EnterTerminal(context.Context, string, bool) error
	})
	if !ok {
		c.commandError(m, errors.New("terminal handoff is unsupported"))
		return
	}
	if err := backend.EnterTerminal(context.Background(), m.SessionID, m.InterruptFirst); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) leaveTerminal(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		LeaveTerminal(context.Context, string) error
	})
	if !ok {
		c.commandError(m, errors.New("terminal handoff is unsupported"))
		return
	}
	if err := backend.LeaveTerminal(context.Background(), m.SessionID); err != nil {
		c.commandError(m, err)
		return
	}
	c.server.broadcastAgents()
	c.commandAck(m, m.SessionID)
}

func (c *connection) shellOpen(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		OpenUserShell(string, uint16, uint16) error
	})
	if !ok {
		c.commandError(m, errors.New("user shell is unsupported"))
		return
	}
	if m.Cols < 0 || m.Cols > 65535 || m.Rows < 0 || m.Rows > 65535 {
		c.commandError(m, errors.New("invalid terminal size"))
		return
	}
	if err := backend.OpenUserShell(m.SessionID, uint16(m.Cols), uint16(m.Rows)); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) shellInput(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	data, err := base64.StdEncoding.DecodeString(m.BytesB64)
	if err != nil {
		c.commandError(m, errors.New("invalid base64 input"))
		return
	}
	if err := sess.UserShellInput(data); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) shellResize(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	if m.Cols < 1 || m.Cols > 65535 || m.Rows < 1 || m.Rows > 65535 {
		c.commandError(m, errors.New("invalid terminal size"))
		return
	}
	if err := sess.UserShellResize(uint16(m.Cols), uint16(m.Rows)); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, sess.ID)
}

func (c *connection) shellClose(m clientMessage) {
	sess, ok := c.requireSession(m)
	if !ok {
		return
	}
	sess.CloseUserShell()
	c.commandAck(m, sess.ID)
}

func (c *connection) authTerminal(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		OpenAuthTerminal(context.Context, string, string, uint16, uint16) error
	})
	if !ok {
		c.commandError(m, errors.New("agent sign-in is unsupported"))
		return
	}
	if m.MethodID == "" || m.Cols < 0 || m.Cols > 65535 || m.Rows < 0 || m.Rows > 65535 {
		c.commandError(m, errors.New("auth_terminal needs methodId and a valid terminal size"))
		return
	}
	// May wake a hibernated agent to learn its sign-in methods.
	if err := backend.OpenAuthTerminal(context.Background(), m.SessionID, m.MethodID, uint16(m.Cols), uint16(m.Rows)); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}
