package modelcall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"sync/atomic"
)

// The features that use models, as the Inference page names them.
const (
	FeatureSearch           = "search"
	FeatureTitles           = "titles"
	FeatureVoicePreparation = "voicePreparation"
	FeatureSpeech           = "speech"
	FeatureTurnTriage       = "turnTriage"
	FeatureAPI              = "api"
)

// CallerSession is the kind of caller that is an agent session: one using /v1,
// or one a feature worked for.
const CallerSession = "session"

// attribution says who a model call is for. It travels in the context, because
// one endpoint client serves several features and callers.
type attribution struct {
	feature  string
	host     string
	kind, id string
	request  *request
}

// request groups the attempts at one request.
type request struct {
	id       string
	attempts atomic.Int32
}

func newRequest() *request {
	raw := make([]byte, 8)
	_, _ = rand.Read(raw) // never fails (crypto/rand)
	return &request{id: hex.EncodeToString(raw)}
}

type attributionKey struct{}

func attributed(ctx context.Context) attribution {
	by, _ := ctx.Value(attributionKey{}).(attribution)
	return by
}

func (by attribution) in(ctx context.Context) context.Context {
	return context.WithValue(ctx, attributionKey{}, by)
}

// WithFeature attributes ctx's calls to a feature.
func WithFeature(ctx context.Context, feature string) context.Context {
	by := attributed(ctx)
	by.feature = feature
	return by.in(ctx)
}

// WithCaller attributes ctx's calls to a session, script run or key.
func WithCaller(ctx context.Context, kind, id string) context.Context {
	by := attributed(ctx)
	by.kind, by.id = kind, id
	return by.in(ctx)
}

// WithRequest makes ctx's calls attempts at one new request.
func WithRequest(ctx context.Context) context.Context {
	by := attributed(ctx)
	by.request = newRequest()
	return by.in(ctx)
}

var (
	validFeature = regexp.MustCompile(`^[A-Za-z]{1,32}$`)
	validRequest = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// ForHost attributes ctx's calls to a request from another host, whose stable
// ID is host; an empty host is this host's own user. feature and requestID are
// what the host sent, and are ignored unless well formed.
func ForHost(ctx context.Context, host, feature, requestID string) context.Context {
	by := attribution{host: host, kind: "host", request: newRequest()}
	if host == "" {
		by.kind = "daemon"
	}
	if validFeature.MatchString(feature) {
		by.feature = feature
	}
	if validRequest.MatchString(requestID) {
		by.request.id = requestID
	}
	return by.in(ctx)
}

// Forwarded returns the feature and request ID to send to a host that will make
// ctx's call.
func Forwarded(ctx context.Context) (feature, requestID string) {
	by := attributed(ctx)
	if by.request != nil {
		requestID = by.request.id
	}
	return by.feature, requestID
}
