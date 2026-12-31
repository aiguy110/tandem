package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"time"
)

// Address is where a peer can be reached. Only ID is trusted; the rest are hints.
type Address struct {
	ID     string   `json:"id"`
	Relays []string `json:"relays"`
	Direct []string `json:"direct"`
}

type Relay struct {
	URL   string `json:"url"`
	Token string `json:"token,omitempty"`
}

type Config struct {
	SecretKey    string   `json:"secret_key"`
	ALPNs        []string `json:"alpns"`
	PublicRelays bool     `json:"public_relays"`
	Relays       []Relay  `json:"relays"`
	ExtraRoots   string   `json:"extra_roots_pem"`
	RelayOnly    bool     `json:"relay_only"`
	PortMapping  bool     `json:"port_mapping"`

	OnAddress func(Address)                `json:"-"`
	OnEvent   func(map[string]interface{}) `json:"-"`
}

// Stream is an accepted stream with the peer identity Iroh authenticated.
type Stream struct {
	net.Conn
	Peer, ALPN string
}

type Transport interface {
	Dial(ctx context.Context, addr Address, alpn string) (net.Conn, error)
	net.Listener
}

func logEvent(e map[string]interface{}) {
	b, _ := json.Marshal(e)
	slog.Info("iroh", "event", string(b), "at", time.Now().Format("15:04:05.000"))
}
