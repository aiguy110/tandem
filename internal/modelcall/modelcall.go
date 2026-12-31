// Package modelcall records the model calls Tandem makes: what asked for each,
// which model answered, how long it took and what it used (docs/inference.md).
// The host that calls an endpoint records the call. Request and response
// content is never recorded.
package modelcall

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	pruneEvery = time.Hour

	// queued calls wait for the writer; past that they are dropped, so a slow
	// disk never holds up a model call.
	queued   = 1024
	maxBatch = 256

	maxName = 200 // bytes kept of a name an endpoint or request supplied
)

// A turnstile proxy names who answered ("cluster" is its own GPUs, anything
// else a hosted provider) and the exact model there.
const (
	ServedByHeader    = "X-Turnstile-Served-By"
	ServedModelHeader = "X-Turnstile-Served-Model"

	servedByCluster = "cluster"
)

// chargesPerUse lists the hosted APIs Tandem's setup and defaults offer, which
// bill every call to the API key.
var chargesPerUse = map[string]bool{"api.openai.com": true, "openrouter.ai": true}

// Store keeps recorded calls.
type Store interface {
	SaveInferenceCalls([]store.InferenceCall) error
	PruneInferenceCalls(callsBefore, hoursBefore int64) (calls, hours int64, err error)
}

// Recorder saves calls in the background. A nil Recorder records nothing.
type Recorder struct {
	store    Store
	onAnswer func(store.InferenceCall)
	calls    chan store.InferenceCall
	dropped  atomic.Int64
	stop     chan struct{}
	stopped  chan struct{}
	stopOnce sync.Once
}

// NewRecorder starts a recorder. onAnswer, when set, is told of each call this
// host's own features and users made that was answered.
func NewRecorder(st Store, onAnswer func(store.InferenceCall)) *Recorder {
	r := &Recorder{store: st, onAnswer: onAnswer, calls: make(chan store.InferenceCall, queued), stop: make(chan struct{}), stopped: make(chan struct{})}
	go r.run()
	return r
}

// Close saves the calls already finished and stops the recorder.
func (r *Recorder) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.stopped
}

func (r *Recorder) run() {
	defer close(r.stopped)
	prune := time.NewTicker(pruneEvery)
	defer prune.Stop()
	r.prune()
	for {
		select {
		case c := <-r.calls:
			r.save(c)
		case <-prune.C:
			r.prune()
		case <-r.stop:
			for {
				select {
				case c := <-r.calls:
					r.save(c)
				default:
					return
				}
			}
		}
	}
}

// save stores first and whatever else is already waiting.
func (r *Recorder) save(first store.InferenceCall) {
	batch := []store.InferenceCall{first}
	for len(batch) < maxBatch {
		select {
		case c := <-r.calls:
			batch = append(batch, c)
			continue
		default:
		}
		break
	}
	if err := r.store.SaveInferenceCalls(batch); err != nil {
		slog.Error("inference calls not recorded", "calls", len(batch), "error", err)
	}
	if n := r.dropped.Swap(0); n > 0 {
		slog.Warn("inference calls not recorded: queue full", "calls", n)
	}
}

func (r *Recorder) prune() {
	now := time.Now()
	calls, hours, err := r.store.PruneInferenceCalls(now.Add(-store.InferenceCallRetention).UnixMilli(), now.Add(-store.InferenceHourRetention).UnixMilli())
	if err != nil {
		slog.Error("old inference calls not deleted", "error", err)
	} else if calls+hours > 0 {
		slog.Info("old inference calls deleted", "calls", calls, "hours", hours)
	}
}

// Target is where a call goes.
type Target struct {
	Kind     string // "chat", "embedding", "decision" or "speech"
	Model    string // the model asked for
	Provider string
	Billing  string
	Stream   bool
	// EndpointModel is the provider's name for Model, when different.
	EndpointModel string
	// ServedOn is set when another host makes the call: its stable ID.
	ServedOn string

	price         *config.ModelPrice
	priceProvider string
}

// Endpoint is a call to a model endpoint with its configured billing and price.
// Without explicit billing, only well-known hosted APIs are classified.
func Endpoint(kind, model, endpoint, billing string, price *config.ModelPrice) Target {
	t := Target{Kind: kind, Model: model, Billing: billing, price: price}
	if u, err := url.Parse(endpoint); err == nil {
		t.Provider = u.Host
		host := strings.ToLower(u.Hostname())
		t.priceProvider = catalogProviderForHost(host)
		if billing == "" && chargesPerUse[host] {
			t.Billing = config.BillingPayPerUse
		}
	}
	return t
}

// Builtin is a call to a model Tandem runs itself on this host's CPU.
func Builtin(kind, model string) Target {
	return Target{Kind: kind, Model: model, Provider: "cpu", Billing: config.BillingLocal}
}

// Call is one call in progress. Exactly one of Done, or Stream's reader
// reaching its end or closing, finishes it. A nil Call does nothing.
type Call struct {
	recorder      *Recorder
	ctx           context.Context
	started       time.Time
	row           store.InferenceCall
	price         *config.ModelPrice
	priceProvider string
	endpointModel string
	finished      atomic.Bool
}

// Begin starts recording a call made on behalf of ctx's feature and caller.
func (r *Recorder) Begin(ctx context.Context, t Target) *Call {
	if r == nil {
		return nil
	}
	by := attributed(ctx)
	if by.request == nil {
		by.request = newRequest()
	}
	started := time.Now()
	return &Call{recorder: r, ctx: ctx, started: started, price: t.price, priceProvider: t.priceProvider, endpointModel: t.EndpointModel, row: store.InferenceCall{
		StartedAt: started.UnixMilli(), RequestID: by.request.id, Attempt: int(by.request.attempts.Add(1)),
		Feature: by.feature, CallerHost: by.host, CallerKind: by.kind, CallerID: by.id,
		Kind: t.Kind, RequestedModel: clip(t.Model), Provider: t.Provider, Billing: t.Billing, Stream: t.Stream, ServedOn: t.ServedOn,
	}}
}

// Response notes the status and who a proxy says served the call.
func (c *Call) Response(resp *http.Response) {
	if c == nil {
		return
	}
	c.row.HTTPStatus = resp.StatusCode
	c.row.ServedModel = clip(resp.Header.Get(ServedModelHeader))
	if served := resp.Header.Get(ServedByHeader); served != "" {
		c.priceProvider = clip(served)
		c.row.Provider += "/" + c.priceProvider
		c.row.Billing = config.BillingPayPerUse
		if served == servedByCluster {
			c.row.Billing = config.BillingLocal
		}
	}
}

// Served names the provider another host used.
func (c *Call) Served(provider string) {
	if c != nil {
		c.row.Provider = provider
	}
}

// Status notes the HTTP status another host got from its endpoint.
func (c *Call) Status(status int) {
	if c != nil {
		c.row.HTTPStatus = status
	}
}

// Characters counts the text a speech request sent.
func (c *Call) Characters(n int) {
	if c != nil {
		count := int64(n)
		c.row.Characters = &count
	}
}

// Done finishes a call whose whole reply arrived, or which failed with err.
func (c *Call) Done(reply Reply, err error) {
	if c == nil || c.finished.Swap(true) {
		return
	}
	c.row.DurationMs = time.Since(c.started).Milliseconds()
	c.row.Outcome = c.outcome(err)
	reply.fill(&c.row)
	c.estimateCost()
	if c.row.Outcome == store.InferenceOK && c.row.CallerHost == "" && c.recorder.onAnswer != nil {
		c.recorder.onAnswer(c.row)
	}
	select {
	case c.recorder.calls <- c.row:
	default:
		c.recorder.dropped.Add(1)
	}
}

func (c *Call) outcome(err error) string {
	var network net.Error
	switch ctxErr := c.ctx.Err(); {
	case err == nil:
		return store.InferenceOK
	case errors.Is(ctxErr, context.Canceled), errors.Is(err, context.Canceled):
		return "canceled"
	case ctxErr != nil, errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "timeout"
	}
	return "error"
}

func clip(s string) string { return s[:min(len(s), maxName)] }

// AnsweredModel is the model that answered c, as far as is known.
func AnsweredModel(c store.InferenceCall) string { return cmp.Or(c.ServedModel, c.RequestedModel) }
