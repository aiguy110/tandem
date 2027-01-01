package rendezvous

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testKeys(seed byte) Keys {
	return Keys{sign: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32)), encrypt: bytes.Repeat([]byte{seed}, 32)}
}

// fakeDHT holds one item. err stands for a network that blocks UDP, hang for a
// put or get that takes too long.
type fakeDHT struct {
	nodes int
	err   error
	hang  bool

	mu   sync.Mutex
	item []byte
	gets int
}

func (d *fakeDHT) wait(ctx context.Context) error {
	if d.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return d.err
}

func (d *fakeDHT) DHTPut(ctx context.Context, _, payload []byte) (int, error) {
	if err := d.wait(ctx); err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.item = bytes.Clone(payload)
	return d.nodes, nil
}

func (d *fakeDHT) DHTGet(ctx context.Context, _ []byte) ([]byte, error) {
	if err := d.wait(ctx); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gets++
	return d.item, nil
}

var errBlocked = errors.New("blocked")

func network(t *testing.T, dht DHT, relays ...http.HandlerFunc) *Network {
	t.Helper()
	n := &Network{DHT: dht, lookupWait: 200 * time.Millisecond, lookupPause: 20 * time.Millisecond, settleWait: 50 * time.Millisecond}
	for _, h := range relays {
		s := httptest.NewServer(h)
		t.Cleanup(func() {
			s.CloseClientConnections() // Publish goes on in the background
			s.Close()
		})
		n.Relays = append(n.Relays, s.URL)
	}
	return n
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// relay stores one item, as a public relay does.
func relay(nodes string) http.HandlerFunc {
	var mu sync.Mutex
	items := map[string][]byte{}
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			items[r.URL.Path], _ = io.ReadAll(r.Body)
			if nodes != "" {
				w.Header().Set("Pkarr-Dht-Stored-Nodes", nodes)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if item := items[r.URL.Path]; item != nil {
			w.Write(item)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

// slow never answers. The server notices that the client left only once the
// body is read.
func slow(_ http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

func sealed(t *testing.T, k Keys) Record {
	t.Helper()
	r, err := k.Seal([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRelayAloneIsEnough(t *testing.T) {
	k := testKeys(1)
	n := network(t, &fakeDHT{err: errBlocked}, relay(""), status(http.StatusInternalServerError))
	if nodes, err := n.Publish(context.Background(), sealed(t, k)); err != nil || nodes != 0 {
		t.Fatalf("Publish = %d, %v", nodes, err)
	}
	if got, err := n.Lookup(context.Background(), k); err != nil || string(got) != "hello" {
		t.Fatalf("Lookup = %q, %v", got, err)
	}
}

func TestPublish(t *testing.T) {
	r := sealed(t, testKeys(1))
	for name, c := range map[string]struct {
		n     *Network
		nodes int
		err   error
	}{
		"returns once enough nodes have it":   {network(t, &fakeDHT{hang: true}, relay("12")), 12, nil},
		"settles for fewer":                   {network(t, &fakeDHT{nodes: 4}, relay(""), slow), 4, nil},
		"fails when nothing takes the record": {network(t, &fakeDHT{err: errBlocked}, status(http.StatusInternalServerError)), 0, ErrUnreachable},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if nodes, err := c.n.Publish(ctx, r); nodes != c.nodes || !errors.Is(err, c.err) {
				t.Fatalf("Publish = %d, %v", nodes, err)
			}
		})
	}
	bad := bytes.Clone(r)
	bad[len(bad)-1] ^= 1
	if _, err := network(t, &fakeDHT{nodes: 20}).Publish(context.Background(), bad); err == nil {
		t.Fatal("a damaged record was published")
	}
}

func TestLookup(t *testing.T) {
	k := testKeys(1)
	r := sealed(t, k)
	forged := sealed(t, testKeys(2))
	serve := func(payload []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.Write(payload) }
	}
	busyOnce := func() http.HandlerFunc {
		var mu sync.Mutex
		asked := 0
		return func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if asked++; asked == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Write(r.payload())
		}
	}
	patient := network(t, &fakeDHT{err: errBlocked}, busyOnce())
	patient.lookupWait = 3 * time.Second
	for name, c := range map[string]struct {
		n   *Network
		err error // nil when the record is found
	}{
		"the first answer wins":             {network(t, &fakeDHT{hang: true}, serve(r.payload())), nil},
		"a forged record is passed over":    {network(t, &fakeDHT{item: r.payload()}, serve(forged.payload()), serve([]byte("junk"))), nil},
		"no record":                         {network(t, &fakeDHT{}, status(http.StatusNotFound)), ErrNotFound},
		"no record, and the DHT is blocked": {network(t, &fakeDHT{err: errBlocked}, status(http.StatusNotFound)), ErrNotFound},
		"only forged records":               {network(t, &fakeDHT{err: errBlocked}, serve(forged.payload())), ErrUnreachable},
		"busy relays do not say \"no\"":     {network(t, &fakeDHT{err: errBlocked}, status(http.StatusTooManyRequests)), ErrUnreachable},
		"a busy relay is asked again":       {patient, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			got, err := c.n.Lookup(ctx, k)
			if !errors.Is(err, c.err) || (c.err == nil) != (string(got) == "hello") {
				t.Fatalf("Lookup = %q, %v", got, err)
			}
		})
	}
}

// A lookup misses a record now and then, so "not found" is tried again.
func TestLookupTriesAgain(t *testing.T) {
	k := testKeys(1)
	dht := &fakeDHT{}
	n := network(t, dht)
	n.lookupWait = 5 * time.Second
	go func() {
		for {
			dht.mu.Lock()
			if dht.gets >= 2 {
				dht.item = sealed(t, k).payload()
				dht.mu.Unlock()
				return
			}
			dht.mu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	if got, err := n.Lookup(context.Background(), k); err != nil || string(got) != "hello" {
		t.Fatalf("Lookup = %q, %v", got, err)
	}
}

// The URL names the record, so it must not reach a log or the user.
func TestRelayErrorsHideTheRecord(t *testing.T) {
	s := httptest.NewServer(status(http.StatusOK))
	s.Close()
	k := testKeys(1)
	n := network(t, &fakeDHT{err: errBlocked})
	n.Relays = []string{s.URL}
	_, putErr := n.Publish(context.Background(), sealed(t, k))
	_, getErr := n.Lookup(context.Background(), k)
	for _, err := range []error{putErr, getErr} {
		if err == nil || strings.Contains(err.Error(), z32.EncodeToString(k.public())) {
			t.Fatalf("error = %v", err)
		}
	}
}
