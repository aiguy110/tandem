package orchestration

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// OwnerUser owns triggers proposed by sessions that belong to no paddler.
const OwnerUser = "user"

// Scopes.
const (
	ScopeOwn = "own"
	ScopeAny = "any"
)

const (
	maxKeywordGroups = 10
	maxGroupTerms    = 10
	maxTermLen       = 64
	maxFields        = 10
)

// Match selects events for a trigger or intent. Matching makes no model call.
type Match struct {
	Kind   string            `json:"kind"`
	Fields map[string]string `json:"fields,omitempty"`
	// Scope is own | any | session:<id> | paddler:<slug> | repo:<abs path>.
	Scope string `json:"scope,omitempty"`
	// Keywords is an OR of groups; a group is an AND of whole-token terms,
	// case-insensitive.
	Keywords [][]string `json:"keywords,omitempty"`
}

// normalize validates m and fills its default scope for owner.
func (m Match) normalize(owner string) (Match, error) {
	fields, ok := kindFields[m.Kind]
	if !ok {
		return m, fmt.Errorf("unknown event kind %q (want one of %s)", m.Kind, strings.Join(eventKinds(), ", "))
	}
	if len(m.Fields) > maxFields {
		return m, fmt.Errorf("at most %d field predicates", maxFields)
	}
	// Paddlers were called identities before v0.47.0; accept the old field
	// and scope names for specs written then.
	if want, ok := m.Fields["identity"]; ok && slices.Contains(fields, "paddler") {
		renamed := maps.Clone(m.Fields)
		delete(renamed, "identity")
		renamed["paddler"] = want
		m.Fields = renamed
	}
	if slug, ok := strings.CutPrefix(strings.TrimSpace(m.Scope), "identity:"); ok {
		m.Scope = "paddler:" + slug
	}
	for name := range m.Fields {
		if !slices.Contains(fields, name) {
			return m, fmt.Errorf("%s events have no field %q (fields: %s)", m.Kind, name, strings.Join(fields, ", "))
		}
	}
	m.Scope = strings.TrimSpace(m.Scope)
	if m.Scope == "" {
		m.Scope = ScopeAny
		if owner != OwnerUser {
			m.Scope = ScopeOwn
		}
	}
	if err := validScope(m.Scope); err != nil {
		return m, err
	}
	if len(m.Keywords) > maxKeywordGroups {
		return m, fmt.Errorf("at most %d keyword groups", maxKeywordGroups)
	}
	groups := make([][]string, 0, len(m.Keywords))
	for _, group := range m.Keywords {
		if len(group) == 0 || len(group) > maxGroupTerms {
			return m, fmt.Errorf("a keyword group needs 1 to %d terms", maxGroupTerms)
		}
		terms := make([]string, 0, len(group))
		for _, term := range group {
			term = strings.ToLower(strings.TrimSpace(term))
			if len(tokenize(term)) == 0 || len(term) > maxTermLen {
				return m, fmt.Errorf("keyword terms need a letter or digit and at most %d characters", maxTermLen)
			}
			terms = append(terms, term)
		}
		groups = append(groups, terms)
	}
	m.Keywords = groups
	if len(m.Keywords) == 0 {
		m.Keywords = nil
	}
	return m, nil
}

func eventKinds() []string {
	kinds := make([]string, 0, len(kindFields))
	for kind := range kindFields {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	return kinds
}

func validScope(scope string) error {
	if scope == ScopeOwn || scope == ScopeAny {
		return nil
	}
	prefix, value, ok := strings.Cut(scope, ":")
	if ok && strings.TrimSpace(value) == value && value != "" {
		switch prefix {
		case "session", "paddler":
			return nil
		case "repo":
			if filepath.IsAbs(value) && filepath.Clean(value) == value {
				return nil
			}
			return errors.New("a repo scope needs a clean absolute path")
		}
	}
	return fmt.Errorf("invalid scope %q (want own, any, session:<id>, paddler:<slug> or repo:<absolute path>)", scope)
}

// subject is an event prepared for matching against many owners.
type subject struct {
	ev     Event
	tokens []string // lowercased tokens of ev.Text
}

func newSubject(ev Event) *subject { return &subject{ev: ev, tokens: tokenize(ev.Text)} }

// matches reports whether m selects the event for owner.
func (m Match) matches(s *subject, owner string) bool {
	ev := s.ev
	if m.Kind != ev.Kind {
		return false
	}
	for name, want := range m.Fields {
		if ev.Fields[name] != want {
			return false
		}
	}
	if !scopeMatches(m.Scope, ev.Scope, owner) {
		return false
	}
	if len(m.Keywords) == 0 {
		return true
	}
	if ev.keywordText(owner) == "" {
		return false
	}
	for _, group := range m.Keywords {
		if groupMatches(group, s.tokens) {
			return true
		}
	}
	return false
}

func scopeMatches(scope string, about Scope, owner string) bool {
	switch scope {
	case ScopeAny:
		return true
	case "", ScopeOwn:
		// "own" for the user means everything the user can see.
		return owner == OwnerUser || about.Paddler == owner
	}
	prefix, value, _ := strings.Cut(scope, ":")
	switch prefix {
	case "session":
		return about.SessionID == value
	case "paddler":
		return about.Paddler == value
	case "repo":
		return about.Repo != "" && filepath.Clean(about.Repo) == value
	}
	return false
}

// groupMatches reports whether every term occurs in tokens as whole tokens; a
// multi-word term must occur as a contiguous run.
func groupMatches(group []string, tokens []string) bool {
	for _, term := range group {
		if !containsRun(tokens, tokenize(term)) {
			return false
		}
	}
	return true
}

func containsRun(tokens, run []string) bool {
	if len(run) == 0 {
		return false
	}
	for i := 0; i+len(run) <= len(tokens); i++ {
		if slices.Equal(tokens[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

// tokenize splits text into lowercased runs of letters and digits.
func tokenize(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}
