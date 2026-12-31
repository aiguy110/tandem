package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/autotitle"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/languagemodel"
	"github.com/aiguy110/tandem/internal/semantic"
	"github.com/aiguy110/tandem/internal/turntriage"
	"github.com/aiguy110/tandem/internal/voice"
)

// The features that use models, as the Inference page names them.
const (
	featureSearch           = "search"
	featureTitles           = "titles"
	featureVoicePreparation = "voicePreparation"
	featureSpeech           = "speech"
	featureTurnTriage       = "turnTriage"
	featureAPI              = "api"
)

// modelAnswer is the provider and model that answered a feature's request.
type modelAnswer struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	At       int64  `json:"at"` // unix milliseconds
}

// answerLog remembers who last answered each feature since the daemon started.
type answerLog struct {
	mu   sync.Mutex
	last map[string]modelAnswer
}

func (l *answerLog) record(feature, provider, model string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	previous, seen := l.last[feature]
	if !seen || previous.Provider != provider || previous.Model != model {
		slog.Info("inference feature answered by", "feature", feature, "provider", provider, "model", model,
			"previous_provider", previous.Provider, "previous_model", previous.Model)
	}
	if l.last == nil {
		l.last = map[string]modelAnswer{}
	}
	l.last[feature] = modelAnswer{provider, model, time.Now().UnixMilli()}
}

func (l *answerLog) get(feature string) *modelAnswer {
	l.mu.Lock()
	defer l.mu.Unlock()
	if answer, ok := l.last[feature]; ok {
		return &answer
	}
	return nil
}

type recordingEmbedder struct {
	semantic.Embedder
	answers *answerLog
}

func (e recordingEmbedder) Embed(ctx context.Context, model string, texts []string) ([][]float32, string, error) {
	vectors, provider, err := e.Embedder.Embed(ctx, model, texts)
	if err == nil {
		e.answers.record(featureSearch, provider, model)
	}
	return vectors, provider, err
}

type recordingJudge struct {
	turnJudge
	answers *answerLog
}

func (j recordingJudge) Judge(ctx context.Context, turn turntriage.Turn) (turntriage.Verdict, error) {
	v, err := j.turnJudge.Judge(ctx, turn)
	if err == nil {
		j.answers.record(featureTurnTriage, v.Backend, v.Model)
	}
	return v, err
}

// endpointHost names an endpoint the way the inference router names its own.
func endpointHost(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Host
	}
	return ""
}

const (
	featureOn           = "on"
	featureOff          = "off"
	featureUnconfigured = "unconfigured"
	featureError        = "error"
)

// inferenceSetting is one value a feature uses. Name is its path in config.yml
// and Source is where the value came from; both are absent from a value that
// cannot be configured.
type inferenceSetting struct {
	Name   string              `json:"name,omitempty"`
	Label  string              `json:"label"`
	Value  string              `json:"value"`
	Source *config.ValueSource `json:"source,omitempty"`
}

// inferenceRoute is where requests for one model go, in the order tried.
type inferenceRoute struct {
	Kind      string               `json:"kind"`
	Model     string               `json:"model"`
	Providers []inference.Provider `json:"providers"`
}

type inferenceFeature struct {
	ID       string             `json:"id"`
	Name     string             `json:"name"`
	State    string             `json:"state"`
	Detail   string             `json:"detail,omitempty"`
	Settings []inferenceSetting `json:"settings"`
	Routes   []inferenceRoute   `json:"routes"`
	Last     *modelAnswer       `json:"last,omitempty"`
}

// inferenceModel is one configured endpoint of settings.inference.
type inferenceModel struct {
	Name          string   `json:"name"` // its path in config.yml
	Kind          string   `json:"kind"`
	Model         string   `json:"model"`
	Endpoint      string   `json:"endpoint"`
	EndpointModel string   `json:"endpointModel,omitempty"`
	APIKeySet     bool     `json:"apiKeySet"`
	Headers       []string `json:"headers"`
	ShareWith     []string `json:"shareWith"`
}

type inferencePage struct {
	Features []inferenceFeature `json:"features"`
	Models   []inferenceModel   `json:"models"`
}

// inferenceSettings describes the model each feature uses. It copies only named
// fields: API keys appear as set or not set, headers by name, and endpoints
// without user info, path or query.
func inferenceSettings(ctx context.Context, cfg config.Config, router *inference.Router, answers *answerLog) inferencePage {
	started := time.Now()
	b := pageBuilder{ctx, cfg, router}
	features := []inferenceFeature{b.search(), b.titles(), b.voicePreparation(), b.speech(), b.turnTriage(), b.api()}
	for i := range features {
		features[i].Last = answers.get(features[i].ID)
		if features[i].Routes == nil {
			features[i].Routes = []inferenceRoute{}
		}
	}
	slog.Info("inference settings read", "features", len(features), "duration_ms", time.Since(started).Milliseconds())
	return inferencePage{Features: features, Models: b.models()}
}

type pageBuilder struct {
	ctx    context.Context
	cfg    config.Config
	router *inference.Router
}

func (b pageBuilder) setting(name, label, value string) inferenceSetting {
	source := b.cfg.Sources[name]
	return inferenceSetting{Name: "settings." + name, Label: label, Value: value, Source: &source}
}

func (b pageBuilder) enabled(name string, on bool) inferenceSetting {
	return b.setting(name, "Enabled", map[bool]string{true: "on", false: "off"}[on])
}

func (b pageBuilder) endpoint(name, endpoint string) inferenceSetting {
	return b.setting(name, "Endpoint", inference.Origin(endpoint))
}

func (b pageBuilder) apiKey(name, key string) inferenceSetting {
	return b.setting(name, "API key", map[bool]string{true: "set", false: "not set"}[key != ""])
}

func fixed(label, value string) inferenceSetting { return inferenceSetting{Label: label, Value: value} }

func timeoutText(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d min", d/time.Minute)
	}
	return fmt.Sprintf("%g s", d.Seconds())
}

func (b pageBuilder) routed(kind, model string) []inferenceRoute {
	return []inferenceRoute{{Kind: kind, Model: model, Providers: b.router.Providers(b.ctx, kind, model)}}
}

func direct(kind, endpoint, model string) []inferenceRoute {
	return []inferenceRoute{{Kind: kind, Model: model, Providers: []inference.Provider{{Kind: inference.ProviderEndpoint, Name: inference.Origin(endpoint), Model: model}}}}
}

func (b pageBuilder) search() inferenceFeature {
	on := b.cfg.Inference.SemanticSearch
	f := inferenceFeature{ID: featureSearch, Name: "Search embeddings", State: featureOff, Settings: []inferenceSetting{
		b.enabled("inference.semanticSearch", on),
		fixed("Model", inference.BuiltinModel),
		fixed("Timeout", timeoutText(semantic.QueryTimeout)+" for a search"),
	}}
	if on {
		f.State = featureOn
		f.Routes = b.routed(inference.KindEmbedding, inference.BuiltinModel)
	}
	return f
}

// languageModel lists the shared language model's settings.
func (b pageBuilder) languageModel() []inferenceSetting {
	m := b.cfg.LanguageModel
	return []inferenceSetting{
		b.endpoint("languageModel.endpoint", m.Endpoint),
		b.apiKey("languageModel.apiKey", m.APIKey),
		b.setting("languageModel.model", "Model", m.Model),
		fixed("Timeout", timeoutText(languagemodel.RequestTimeout)),
	}
}

func (b pageBuilder) titles() inferenceFeature {
	c := b.cfg.AutoTitle
	f := inferenceFeature{ID: featureTitles, Name: "Session titles", State: featureOn, Settings: []inferenceSetting{
		b.enabled("autoTitle.enabled", c.Enabled),
		b.setting("autoTitle.backend", "Backend", c.Backend),
	}}
	switch c.Backend {
	case config.AutoTitleLocal:
		f.Settings = append(f.Settings, fixed("Model", autotitle.ModelName), fixed("Timeout", timeoutText(autotitle.RequestTimeout)))
		f.Routes = []inferenceRoute{{Kind: inference.KindChat, Model: autotitle.ModelName, Providers: []inference.Provider{{Kind: inference.ProviderBuiltin, Name: "cpu", Model: autotitle.ModelName}}}}
	case config.AutoTitleLanguageModel:
		f.Settings = append(f.Settings, b.languageModel()...)
		if _, err := languagemodel.New(b.cfg.LanguageModel); err != nil {
			f.State, f.Detail = featureUnconfigured, "This backend needs a valid endpoint and model in settings.languageModel."
		} else {
			f.Routes = direct(inference.KindChat, b.cfg.LanguageModel.Endpoint, b.cfg.LanguageModel.Model)
		}
	default:
		f.State, f.Detail = featureError, fmt.Sprintf("Unknown backend; use %s or %s.", config.AutoTitleLocal, config.AutoTitleLanguageModel)
	}
	if !c.Enabled {
		f.State, f.Detail, f.Routes = featureOff, "", nil
	}
	return f
}

// voiceState is shared by both steps of rendering a message as audio. A daemon
// with voice on and misconfigured does not start.
func (b pageBuilder) voiceState() string {
	switch {
	case b.cfg.Voice.Enabled:
		return featureOn
	case b.cfg.Voice.TTSEndpoint == "":
		return featureUnconfigured
	default:
		return featureOff
	}
}

func (b pageBuilder) voicePreparation() inferenceFeature {
	f := inferenceFeature{ID: featureVoicePreparation, Name: "Voice preparation", State: b.voiceState(),
		Settings: append([]inferenceSetting{b.enabled("voice.enabled", b.cfg.Voice.Enabled)}, b.languageModel()...)}
	if f.State == featureOn {
		f.Routes = direct(inference.KindChat, b.cfg.LanguageModel.Endpoint, b.cfg.LanguageModel.Model)
	}
	return f
}

func (b pageBuilder) speech() inferenceFeature {
	c := b.cfg.Voice
	f := inferenceFeature{ID: featureSpeech, Name: "Speech", State: b.voiceState(), Settings: []inferenceSetting{
		b.enabled("voice.enabled", c.Enabled),
		b.endpoint("voice.ttsEndpoint", c.TTSEndpoint),
		b.apiKey("voice.ttsApiKey", c.TTSAPIKey),
		b.setting("voice.ttsModel", "Model", c.TTSModel),
		b.setting("voice.ttsVoice", "Voice", c.TTSVoice),
		b.setting("voice.ttsFormat", "Format", c.TTSFormat),
		fixed("Timeout", timeoutText(voice.RequestTimeout)),
	}}
	if f.State == featureOn {
		f.Routes = direct("speech", c.TTSEndpoint, c.TTSModel)
	}
	return f
}

func (b pageBuilder) turnTriage() inferenceFeature {
	c := b.cfg.TurnTriage
	f := inferenceFeature{ID: featureTurnTriage, Name: "Turn triage", State: featureOff, Settings: []inferenceSetting{
		b.enabled("turnTriage.enabled", c.Enabled),
		b.setting("turnTriage.backend", "Backend", c.Backend),
	}}
	timeout := c.Timeout
	if c.Backend == config.TurnTriageEndpoint {
		f.Settings = append(f.Settings, b.endpoint("turnTriage.endpoint", c.Endpoint), b.apiKey("turnTriage.apiKey", c.APIKey))
		if timeout == 0 {
			timeout = turntriage.DefaultTimeout
		}
	}
	f.Settings = append(f.Settings, b.setting("turnTriage.model", "Model", c.Model), b.setting("turnTriage.timeout", "Timeout", timeoutText(timeout)))
	if !c.Enabled {
		return f
	}
	f.State = featureOn
	if c.Backend == config.TurnTriageInference {
		f.Routes = b.routed(inference.KindDecision, c.Model)
		return f
	}
	if _, err := turntriage.New(c, nil); err != nil {
		f.State, f.Detail = featureError, "The endpoint must be an absolute HTTP(S) URL."
		return f
	}
	f.Detail = fmt.Sprintf("Tries the endpoint up to %d times.", turntriage.Attempts)
	f.Routes = direct(inference.KindDecision, c.Endpoint, c.Model)
	return f
}

// api describes /v1, which serves every model this host can reach.
func (b pageBuilder) api() inferenceFeature {
	f := inferenceFeature{ID: featureAPI, Name: "/v1 API", State: featureOn, Settings: []inferenceSetting{},
		Detail: "Serves sessions, scripts and named keys. The request names the model."}
	seen := map[[2]string]bool{}
	for _, m := range b.router.Models(b.ctx) {
		key := [2]string{m.Kind, m.ID}
		if !seen[key] {
			seen[key] = true
			f.Routes = append(f.Routes, b.routed(m.Kind, m.ID)...)
		}
	}
	return f
}

func (b pageBuilder) models() []inferenceModel {
	out := []inferenceModel{}
	add := func(list, kind string, providers []config.ModelProvider) {
		for i, p := range providers {
			m := inferenceModel{Name: fmt.Sprintf("settings.inference.%s[%d]", list, i), Kind: kind, Model: p.Model,
				Endpoint: inference.Origin(p.Endpoint), EndpointModel: p.EndpointModel, APIKeySet: p.APIKey != "",
				Headers: slices.Sorted(maps.Keys(p.Headers)), ShareWith: p.ShareWith}
			if m.Headers == nil {
				m.Headers = []string{}
			}
			if m.ShareWith == nil {
				m.ShareWith = []string{}
			}
			out = append(out, m)
		}
	}
	add("embeddings", inference.KindEmbedding, b.cfg.Inference.Embeddings)
	add("chat", inference.KindChat, b.cfg.Inference.Chat)
	add("decisions", inference.KindDecision, b.cfg.Inference.Decisions)
	return out
}
