package config

// Where a resolved value came from.
//
//ts:name ValueSourceKind
const (
	SourceEnv     = "env"
	SourceConfig  = "config"
	SourceDefault = "default"
	SourceUnset   = "unset"
)

// ValueSource says where a resolved setting came from. Name is the environment
// variable or the config.yml path that supplied it, which is another setting's
// name when the value was inherited.
//
//ts:name InferenceValueSource
type ValueSource struct {
	Kind string `json:"kind" ts:"ValueSourceKind"`
	Name string `json:"name,omitempty"`
}

// Sources maps a setting's path below settings in config.yml (such as
// "turnTriage.apiKey") to where its resolved value came from. The resolvers
// fill it as they choose each value.
type Sources map[string]ValueSource

func envSource(name string) ValueSource { return ValueSource{Kind: SourceEnv, Name: name} }

func configSource(key string) ValueSource {
	return ValueSource{Kind: SourceConfig, Name: "settings." + key}
}

// set records key as read from config.yml, or as Tandem's default.
func (s Sources) set(key string, configured bool) {
	if configured {
		s[key] = configSource(key)
	} else {
		s[key] = ValueSource{Kind: SourceDefault}
	}
}

type candidate struct {
	source ValueSource
	value  string
}

// first returns the first nonempty candidate and records its source under key.
func (s Sources) first(key string, candidates ...candidate) string {
	for _, c := range candidates {
		if c.value != "" {
			s[key] = c.source
			return c.value
		}
	}
	s[key] = ValueSource{Kind: SourceUnset}
	return ""
}
