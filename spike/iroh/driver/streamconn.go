package main

import (
	"net"

	"github.com/tmc/go-iroh/iroh"
)

// streamConn makes a go-iroh stream a net.Conn.
type streamConn struct {
	*iroh.Stream
	conn *iroh.Conn
}

func (s streamConn) LocalAddr() net.Addr  { return s.conn.LocalAddr() }
func (s streamConn) RemoteAddr() net.Addr { return s.conn.RemoteAddr() }
func (s streamConn) Close() error         { s.CancelRead(0); return s.Stream.Close() }
