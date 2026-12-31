package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/modelcall"
)

func pageFor(cfg config.Config, answers *answerLog) (map[string]inferenceFeature, inferencePage) {
	page := inferenceSettings(context.Background(), cfg, inference.New(cfg.Inference, nil), answers)
	byID := map[string]inferenceFeature{}
	for _, f := range page.Features {
		byID[f.ID] = f
	}
	return byID, page
}

func TestInferenceSettingsNeverContainSecrets(t *testing.T) {
	const url = "https://SECRETuser:SECRETpw@gpu.example:8443/SECRETpath?key=SECRETquery"
	provider := config.ModelProvider{Model: "m", Endpoint: url, APIKey: "SECRETkey", Headers: map[string]string{"X-Upstream": "SECRETheader"}, ShareWith: []string{"laptop-*"}}
	cfg := config.Config{
		LanguageModel: config.LanguageModelConfig{Endpoint: url, APIKey: "SECRETkey", Model: "chatty"},
		Voice:         config.VoiceConfig{Enabled: true, Instructions: "SECRETinstructions", TTSEndpoint: url, TTSAPIKey: "SECRETkey", TTSModel: "tts"},
		AutoTitle:     config.AutoTitleConfig{Enabled: true, Backend: config.AutoTitleLanguageModel},
		TurnTriage:    config.TurnTriageConfig{Enabled: true, Backend: config.TurnTriageEndpoint, Endpoint: url, APIKey: "SECRETkey", Model: "judge"},
		Inference:     config.InferenceConfig{Embeddings: []config.ModelProvider{provider}, Chat: []config.ModelProvider{provider}, Decisions: []config.ModelProvider{provider}, SemanticSearch: true},
	}
	features, page := pageFor(cfg, &answerLog{})
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SECRET") {
		t.Fatalf("page contains a secret: %s", raw)
	}
	for id, f := range features {
		if f.State != featureOn {
			t.Errorf("%s is %s: %s", id, f.State, f.Detail)
		}
	}
	if got := features[modelcall.FeatureTurnTriage].Routes[0].Providers[0]; got.Name != "https://gpu.example:8443" || got.Model != "judge" {
		t.Fatalf("triage goes to %+v", got)
	}
	if len(page.Models) != 3 || page.Models[2].Name != "settings.inference.decisions[0]" || !page.Models[2].APIKeySet || page.Models[2].Headers[0] != "X-Upstream" {
		t.Fatalf("models = %+v", page.Models)
	}

	// A malformed endpoint may hold a key anywhere.
	cfg.LanguageModel.Endpoint, cfg.TurnTriage.Endpoint = "SECRET not a url", "%zzSECRET"
	features, page = pageFor(cfg, &answerLog{})
	if raw, _ = json.Marshal(page); strings.Contains(string(raw), "SECRET") {
		t.Fatalf("page contains a malformed endpoint: %s", raw)
	}
	if features[modelcall.FeatureTitles].State != featureUnconfigured || features[modelcall.FeatureTurnTriage].State != featureError {
		t.Fatalf("titles %+v, triage %+v", features[modelcall.FeatureTitles], features[modelcall.FeatureTurnTriage])
	}
}

func TestInferenceSettingsStatesAndLastAnswer(t *testing.T) {
	cfg := config.Config{
		AutoTitle:  config.AutoTitleConfig{Enabled: true, Backend: "nonsense"},
		TurnTriage: config.TurnTriageConfig{Enabled: true, Backend: config.TurnTriageInference, Model: "missing"},
		Voice:      config.VoiceConfig{TTSEndpoint: "https://tts.example"},
	}
	answers := &answerLog{}
	answers.record(modelcall.FeatureTurnTriage, "gpu/openrouter", "judge-2")
	features, _ := pageFor(cfg, answers)
	for id, want := range map[string]string{modelcall.FeatureSearch: featureOff, modelcall.FeatureTitles: featureError, modelcall.FeatureSpeech: featureOff, modelcall.FeatureTurnTriage: featureOn} {
		if got := features[id].State; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	triage := features[modelcall.FeatureTurnTriage]
	if len(triage.Routes) != 1 || len(triage.Routes[0].Providers) != 0 {
		t.Errorf("a model nobody serves has providers: %+v", triage.Routes)
	}
	if triage.Last == nil || triage.Last.Provider != "gpu/openrouter" || triage.Last.Model != "judge-2" || features[modelcall.FeatureSearch].Last != nil {
		t.Errorf("last answers: triage %+v, search %+v", triage.Last, features[modelcall.FeatureSearch].Last)
	}
	cfg.Voice.TTSEndpoint = ""
	cfg.AutoTitle.Enabled = false
	features, _ = pageFor(cfg, answers)
	if features[modelcall.FeatureSpeech].State != featureUnconfigured || features[modelcall.FeatureTitles].State != featureOff {
		t.Errorf("speech is %s, titles %s", features[modelcall.FeatureSpeech].State, features[modelcall.FeatureTitles].State)
	}
}
