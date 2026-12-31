// Command spike serves and dials HTTP over Iroh, with either the embedded Rust helper or
// the pure-Go port, to compare them under the same conditions.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const alpn = "tandem/spike/1"

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "serve" && os.Args[1] != "dial") {
		fmt.Fprintln(os.Stderr, "usage: spike serve|dial [flags]")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}

type peerKey struct{}

func run(mode string, args []string) error {
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	impl := fs.String("impl", "rust", "rust or go")
	keyFile := fs.String("key", "", "secret key file, created if missing")
	public := fs.Bool("public", false, "use Iroh's public relays")
	relayURL := fs.String("relay", "", "custom relay URL")
	token := fs.String("token", "", "custom relay token")
	ca := fs.String("ca", "", "extra relay CA (PEM file)")
	relayOnly := fs.Bool("relay-only", false, "never use a direct path")
	portmap := fs.Bool("portmap", false, "ask the router for a port mapping")
	addrFile := fs.String("addr", "addr.json", "serve writes its address here; dial reads it")
	idRelay := fs.Bool("no-direct-hints", false, "dial: drop direct addresses from the peer address")
	duration := fs.Duration("for", 5*time.Second, "dial: how long to ping")
	mb := fs.Int("mb", 0, "dial: then download this many MB")
	fs.Parse(args)

	sk, err := loadKey(*keyFile)
	if err != nil {
		return err
	}
	cfg := Config{SecretKey: sk, ALPNs: []string{alpn}, PublicRelays: *public, Relays: []Relay{}, RelayOnly: *relayOnly, PortMapping: *portmap, OnEvent: logEvent}
	if *relayURL != "" {
		cfg.Relays = append(cfg.Relays, Relay{*relayURL, *token})
	}
	if *ca != "" {
		pem, err := os.ReadFile(*ca)
		if err != nil {
			return err
		}
		cfg.ExtraRoots = string(pem)
	}
	cfg.OnAddress = func(a Address) {
		if mode != "serve" {
			return
		}
		b, _ := json.Marshal(a)
		os.WriteFile(*addrFile+".tmp", b, 0o600)
		os.Rename(*addrFile+".tmp", *addrFile)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start := map[string]func(context.Context, Config) (Transport, error){"rust": startHelper, "go": startPureGo}[*impl]
	began := time.Now()
	t, err := start(ctx, cfg)
	if err != nil {
		return err
	}
	defer t.Close()
	fmt.Printf("started %s in %s\n", *impl, time.Since(began).Round(time.Millisecond))
	if mode == "serve" {
		return serve(ctx, t)
	}
	return dial(ctx, t, *addrFile, *idRelay, *duration, *mb)
}

func loadKey(path string) (string, error) {
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			return string(b), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	b := make([]byte, 32)
	rand.Read(b)
	sk := hex.EncodeToString(b)
	if path == "" {
		return sk, nil
	}
	return sk, os.WriteFile(path, []byte(sk), 0o600)
}

func serve(ctx context.Context, t Transport) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Context().Value(peerKey{}).(string))
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("mb"))
		buf := make([]byte, 1<<20)
		for range n {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	srv := &http.Server{Handler: mux, ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, peerKey{}, c.(Stream).Peer)
	}}
	go func() { <-ctx.Done(); srv.Close() }()
	if err := srv.Serve(t); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func dial(ctx context.Context, t Transport, addrFile string, noDirect bool, d time.Duration, mb int) error {
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		b, err := os.ReadFile(addrFile) // read each time, so a changed address is picked up
		if err != nil {
			return nil, err
		}
		var a Address
		if err := json.Unmarshal(b, &a); err != nil {
			return nil, err
		}
		if noDirect {
			a.Direct = []string{}
		}
		return t.Dial(ctx, a, alpn)
	}}}
	get := func(path string, timeout time.Duration) (int64, string, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://peer"+path, nil)
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		if path == "/ping" {
			b, err := io.ReadAll(resp.Body)
			return int64(len(b)), string(b), err
		}
		n, err := io.Copy(io.Discard, resp.Body)
		return n, "", err
	}
	var ok, failed int
	var first, worst, last time.Duration
	var peer string
	var lastErr error
	for end := time.Now().Add(d); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
		at := time.Now()
		_, p, err := get("/ping", 20*time.Second)
		last = time.Since(at)
		if err != nil {
			failed, lastErr = failed+1, err
			client.CloseIdleConnections()
			continue
		}
		if ok++; ok == 1 {
			first, peer = last, p
		} else {
			worst = max(worst, last)
		}
	}
	fmt.Printf("RESULT ok=%d failed=%d first=%s worst=%s last=%s server_saw=%.10s\n", ok, failed, first.Round(time.Millisecond), worst.Round(time.Millisecond), last.Round(100*time.Microsecond), peer)
	if lastErr != nil {
		fmt.Println("last error:", lastErr)
	}
	if ok == 0 {
		return errors.New("no ping succeeded")
	}
	if mb > 0 {
		at := time.Now()
		n, _, err := get("/big?mb="+strconv.Itoa(mb), 2*time.Minute)
		if err != nil {
			return err
		}
		fmt.Printf("BULK %d MB at %.2f Mbit/s\n", n>>20, float64(n)*8/1e6/time.Since(at).Seconds())
	}
	return nil
}
