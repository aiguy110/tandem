package rendezvous

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Enough is how many DHT nodes must have a record for it to be found reliably.
const Enough = 10

const (
	publishWait = 45 * time.Second // for each way of publishing
	// settleWait is how much longer Publish waits for a better result once some
	// way worked.
	settleWait = 10 * time.Second
	// lookupWait is for how long "not found" is tried again: a lookup misses a
	// record that is there now and then.
	lookupWait  = 15 * time.Second
	lookupPause = 3 * time.Second
	getTimeout  = 15 * time.Second
	maxPayload  = sigSize + seqSize + 1000
)

var (
	ErrNotFound    = errors.New("no record found")
	ErrUnreachable = errors.New("neither the BitTorrent DHT nor a relay for it can be reached")
)

// DHT is the Mainline DHT. Payloads are signature, sequence number and value,
// as relays take them.
type DHT interface {
	// DHTPut returns how many nodes stored the item.
	DHTPut(ctx context.Context, key, payload []byte) (int, error)
	// DHTGet returns nil when there is no item.
	DHTGet(ctx context.Context, key []byte) ([]byte, error)
}

// Relays are the public HTTPS relays that read from and write to the DHT, for
// networks that block it.
var Relays = []string{"https://pkarr.pubky.org", "https://relay.pkarr.org"}

// Network publishes and finds records, through the DHT and all relays at once.
type Network struct {
	DHT    DHT
	Relays []string
	Client *http.Client // nil is http.DefaultClient

	lookupWait, lookupPause, settleWait time.Duration // tests shorten them
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// way is one way to reach the DHT.
type way struct {
	name string
	put  func(ctx context.Context, r Record) (int, error)
	get  func(ctx context.Context, key []byte) ([]byte, error)
}

func (n *Network) ways() []way {
	out := []way{{"dht", func(ctx context.Context, r Record) (int, error) { return n.DHT.DHTPut(ctx, r.key(), r.payload()) }, n.DHT.DHTGet}}
	for _, base := range n.Relays {
		base = strings.TrimSuffix(base, "/") + "/"
		name := base
		if u, err := url.Parse(base); err == nil {
			name = u.Host
		}
		out = append(out, way{name,
			func(ctx context.Context, r Record) (int, error) { return n.relayPut(ctx, base, r) },
			func(ctx context.Context, key []byte) ([]byte, error) { return n.relayGet(ctx, base, key) }})
	}
	return out
}

// Publish stores r and returns how many DHT nodes are known to have it, which
// is 0 if only a relay that does not say took it. It fails when nothing took
// the record. Ways that are still busy when it returns go on for a while.
func (n *Network) Publish(ctx context.Context, r Record) (int, error) {
	if !r.valid() {
		return 0, errInvalid
	}
	type result struct {
		nodes int
		err   error
	}
	ways := n.ways()
	results := make(chan result, len(ways))
	began := time.Now()
	for _, w := range ways {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishWait)
			defer cancel()
			nodes, err := w.put(ctx, r)
			slog.Info("phrase record published", "way", w.name, "nodes", nodes, "took", time.Since(began).Round(time.Millisecond), "error", err)
			results <- result{nodes, err}
		}()
	}
	best, took := 0, false
	var failed []error
	var settle <-chan time.Time
	for range ways {
		select {
		case res := <-results:
			if res.err != nil {
				failed = append(failed, res.err)
				continue
			}
			best = max(best, res.nodes)
			if best >= Enough {
				return best, nil
			}
			if !took {
				took, settle = true, time.After(or(n.settleWait, settleWait))
			}
		case <-settle:
			return best, nil
		case <-ctx.Done():
			if took {
				return best, nil
			}
			return 0, ctx.Err()
		}
	}
	if !took {
		return 0, fmt.Errorf("%w: %w", ErrUnreachable, errors.Join(failed...))
	}
	return best, nil
}

// Lookup returns what the record of these keys holds, taking the first valid
// answer. ErrNotFound means that the DHT was reached and has no such record.
func (n *Network) Lookup(ctx context.Context, k Keys) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		plain []byte // set when found
		heard bool   // some answer was "not found"
		err   error
	}
	ways := n.ways()
	results := make(chan result, len(ways))
	began := time.Now()
	until := began.Add(or(n.lookupWait, lookupWait))
	for _, w := range ways {
		go func() {
			var res result
			for try := 1; ; try++ {
				plain, err := lookupOnce(ctx, w, k)
				if ctx.Err() != nil {
					results <- result{err: ctx.Err()}
					return
				}
				slog.Info("phrase record looked up", "way", w.name, "found", plain != nil, "try", try, "took", time.Since(began).Round(time.Millisecond), "error", err)
				if plain != nil {
					results <- result{plain: plain}
					return
				}
				pause := or(n.lookupPause, lookupPause)
				var busy *busyError
				if errors.As(err, &busy) {
					pause = max(pause, busy.after)
				}
				if res.err = err; err == nil {
					res.heard = true
				}
				if time.Now().Add(pause).After(until) {
					results <- res
					return
				}
				select {
				case <-time.After(pause):
				case <-ctx.Done():
				}
			}
		}()
	}
	heard := false
	var failed []error
	for range ways {
		res := <-results
		if res.plain != nil {
			return res.plain, nil
		}
		heard = heard || res.heard
		failed = append(failed, res.err)
	}
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case heard:
		return nil, ErrNotFound
	}
	return nil, fmt.Errorf("%w: %w", ErrUnreachable, errors.Join(failed...))
}

// lookupOnce returns nil when there is no record. One that does not open comes
// from a broken or hostile relay.
func lookupOnce(ctx context.Context, w way, k Keys) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, getTimeout)
	defer cancel()
	payload, err := w.get(ctx, k.public())
	if err != nil || payload == nil {
		return nil, err
	}
	return k.open(payload)
}

// busyError is a relay's request to come back later.
type busyError struct{ after time.Duration }

func (e *busyError) Error() string { return "the relay is busy" }

func (n *Network) relay(ctx context.Context, method, base string, key, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, base+z32.EncodeToString(key), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	client := n.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, unwrapURL(err)
	}
	if res.StatusCode == http.StatusTooManyRequests {
		res.Body.Close()
		sec, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		return nil, &busyError{time.Duration(min(max(sec, 1), 60)) * time.Second}
	}
	return res, nil
}

// unwrapURL drops the URL from an error, which names the record.
func unwrapURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (n *Network) relayPut(ctx context.Context, base string, r Record) (int, error) {
	for {
		res, err := n.relay(ctx, http.MethodPut, base, r.key(), r.payload())
		var busy *busyError
		if errors.As(err, &busy) {
			select {
			case <-time.After(busy.after):
				continue
			case <-ctx.Done():
				return 0, err
			}
		}
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			return 0, fmt.Errorf("the relay answered with status %d", res.StatusCode)
		}
		nodes, _ := strconv.Atoi(res.Header.Get("Pkarr-Dht-Stored-Nodes"))
		return nodes, nil
	}
}

func (n *Network) relayGet(ctx context.Context, base string, key []byte) ([]byte, error) {
	res, err := n.relay(ctx, http.MethodGet, base, key, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, nil
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the relay answered with status %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, maxPayload))
}
