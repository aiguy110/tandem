package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"
)

// listen binds the HTTP port. Nothing is answered on it until serve.
func (d *server) listen(ctx context.Context) error {
	var err error
	d.listener, err = net.Listen("tcp", net.JoinHostPort(d.cfg.Host, strconv.Itoa(d.cfg.Port)))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	d.onStop(func() { d.listener.Close() })
	d.port = d.listener.Addr().(*net.TCPAddr).Port
	d.displayHost = d.cfg.Host
	if d.displayHost == "0.0.0.0" || d.displayHost == "::" {
		d.displayHost = "127.0.0.1"
	}
	d.origin = "http://" + net.JoinHostPort(d.displayHost, strconv.Itoa(d.port))
	d.bootstrapURL = d.origin + "/#t=" + d.token
	return nil
}

// serve starts answering HTTP.
func (d *server) serve(ctx context.Context) error {
	d.httpServer = &http.Server{Handler: d.handler, ReadHeaderTimeout: 10 * time.Second}
	d.serveErr = make(chan error, 1)
	go func() { d.serveErr <- d.httpServer.Serve(d.listener) }()
	return nil
}

// announce prints the addresses, and the line that start scripts wait for.
func (d *server) announce() {
	fmt.Fprintf(d.stdout, "tandem · http on %s:%d · home %s\n", d.cfg.Host, d.port, d.cfg.Home)
	fmt.Fprintln(d.stdout, "websocket: authenticated subscriptions and replay enabled")
	fmt.Fprintf(d.stdout, "bootstrap: %s\n", d.bootstrapURL)
	fmt.Fprintf(d.stdout, "TANDEM_READY port=%d token=%s\n", d.port, d.token)
}

// wait serves until ctx ends, a deferred shutdown is due or the server fails,
// then lets open requests finish.
func (d *server) wait(ctx context.Context) error {
	select {
	case err := <-d.serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	case <-d.deferred.ready:
	}
	// Calls waiting for the user would hold the server's shutdown back.
	d.stopPreapprovals()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.httpServer.Shutdown(shutdownCtx); err != nil {
		return err
	}
	err := <-d.serveErr
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
