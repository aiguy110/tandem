package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSourcesFollowTheValueThatWon(t *testing.T) {
	o := options(t, map[string]string{
		"TANDEM_LANGUAGE_MODEL_MODEL": "env-model", "TANDEM_VOICE_CLEANUP_API_KEY": "legacy-key",
		"TANDEM_VOICE_TTS_ENDPOINT": "", "TANDEM_AUTO_TITLE": "languageModel",
	})
	home := o.Env["TANDEM_HOME"]
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.yml"), []byte(`settings:
  voice:
    enabled: true
    cleanupEndpoint: https://openrouter.ai/api/v1/chat/completions
    ttsEndpoint: https://tts.example/v1/audio/speech
  languageModel:
    model: file-model
  turnTriage:
    enabled: true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	if c.LanguageModel.Model != "env-model" || c.TurnTriage.APIKey != "legacy-key" || c.Voice.TTSEndpoint != "https://tts.example/v1/audio/speech" {
		t.Fatalf("resolved %+v %+v %+v", c.LanguageModel, c.TurnTriage, c.Voice)
	}
	for key, want := range map[string]ValueSource{
		"languageModel.model":      {SourceEnv, "TANDEM_LANGUAGE_MODEL_MODEL"},
		"languageModel.endpoint":   {SourceConfig, "settings.voice.cleanupEndpoint"},
		"languageModel.apiKey":     {SourceEnv, "TANDEM_VOICE_CLEANUP_API_KEY"},
		"turnTriage.enabled":       {SourceConfig, "settings.turnTriage.enabled"},
		"turnTriage.endpoint":      {SourceDefault, ""},
		"turnTriage.apiKey":        {SourceEnv, "TANDEM_VOICE_CLEANUP_API_KEY"},
		"voice.ttsEndpoint":        {SourceConfig, "settings.voice.ttsEndpoint"},
		"voice.ttsApiKey":          {SourceUnset, ""},
		"voice.ttsVoice":           {SourceDefault, ""},
		"autoTitle.enabled":        {SourceEnv, "TANDEM_AUTO_TITLE"},
		"autoTitle.backend":        {SourceEnv, "TANDEM_AUTO_TITLE"},
		"inference.semanticSearch": {SourceDefault, ""},
	} {
		if got := c.Sources[key]; got != want {
			t.Errorf("%s came from %+v, want %+v", key, got, want)
		}
	}
}
