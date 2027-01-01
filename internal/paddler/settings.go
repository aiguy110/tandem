package paddler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/orchestration"
	"gopkg.in/yaml.v3"
)

// Settings are the paddler.md session defaults a user edits as a form. A nil
// field is left as it is.
//
//ts:name PaddlerSettings
type Settings struct {
	// DefaultRepo is an absolute path; "" falls back to the first workspace,
	// then the home repository.
	DefaultRepo *string `json:"defaultRepo,omitempty"`
	// Browser is a saved browser profile reference; "" uses the launch
	// profile's own.
	Browser *string `json:"browser,omitempty"`
	// Launch is the harness and settings new sessions start with. An empty
	// Agent and Harness go back to the repository's most recent profile.
	Launch *LaunchSettings `json:"launch,omitempty"`
}

type LaunchSettings struct {
	Agent   string                   `json:"agent,omitempty"`
	Harness string                   `json:"harness,omitempty"`
	Profile agentadapter.ProfileSpec `json:"profile"`
}

// UpdateSettings changes the session defaults in paddler.md's frontmatter,
// keeping its charter, other fields and comments. Launch settings are stored
// as a reference to the matching launch profile, which is created if missing.
func (s *Service) UpdateSettings(ctx context.Context, slug string, next Settings) error {
	if err := validateSlug(slug); err != nil {
		return err
	}
	var fields []frontmatterField
	if repo := next.DefaultRepo; repo != nil {
		if *repo != "" {
			if _, err := canonicalRepo(ctx, expandHome(*repo, s.opts.UserHome)); err != nil {
				return fmt.Errorf("default repo: %w", err)
			}
		}
		fields = append(fields, frontmatterField{"defaultRepo", *repo})
	}
	if next.Browser != nil {
		fields = append(fields, frontmatterField{"browser", *next.Browser})
	}
	if l := next.Launch; l != nil {
		id := ""
		if l.Agent != "" || l.Harness != "" {
			var err error
			if id, err = s.ensureProfile(l); err != nil {
				return err
			}
			// The profile carries the permission mode the user chose, which
			// an older override would silently replace.
			fields = append(fields, frontmatterField{"permissionMode", ""})
		}
		fields = append(fields, frontmatterField{"profile", id})
	}
	if len(fields) == 0 {
		return errors.New("no paddler settings to change")
	}
	defer s.changed()
	defer s.gate(slug)()
	row, err := s.lookup(slug)
	if err != nil {
		return err
	}
	h, err := s.existingHome(ctx, row.Home)
	if err != nil {
		return err
	}
	unlock := h.lock()
	f, err := h.files()
	unlock()
	if err != nil {
		return err
	}
	text, err := setFrontmatter(f.PaddlerMd, fields)
	if err != nil {
		return err
	}
	if text == f.PaddlerMd {
		return nil
	}
	if err := s.saveUpdate(ctx, h, &text, nil, &f.PaddlerMd, "settings"); err != nil {
		return err
	}
	slog.Info("paddler settings changed", "paddler", slug, "fields", fields)
	return nil
}

// SessionOverrides resolves settings the user chose for one session only,
// creating the matching launch profile if missing. paddler.md is unchanged.
func (s *Service) SessionOverrides(next Settings) (*orchestration.SessionOverrides, error) {
	if next.DefaultRepo != nil {
		return nil, errors.New("the default repo cannot be changed for a single session")
	}
	o := &orchestration.SessionOverrides{Browser: next.Browser}
	if l := next.Launch; l != nil {
		id := ""
		if l.Agent != "" || l.Harness != "" {
			var err error
			if id, err = s.ensureProfile(l); err != nil {
				return nil, err
			}
		}
		o.Profile = &id
	}
	if o.Profile == nil && o.Browser == nil {
		return nil, errors.New("no session settings to change")
	}
	return o, nil
}

func (s *Service) ensureProfile(l *LaunchSettings) (string, error) {
	id, err := s.opts.Sessions.EnsureProfile(l.Agent, l.Harness, l.Profile)
	if err != nil {
		return "", fmt.Errorf("launch settings: %w", err)
	}
	return id, nil
}

// override applies one session's settings to the charter's defaults.
func (m Manifest) override(o *orchestration.SessionOverrides) Manifest {
	if o == nil {
		return m
	}
	if o.Profile != nil {
		m.Profile = *o.Profile
		if m.Profile != "" {
			// As in UpdateSettings, the profile carries the chosen mode.
			m.PermissionMode = ""
		}
	}
	if o.Browser != nil {
		m.Browser = *o.Browser
	}
	return m
}

type frontmatterField struct{ Key, Value string }

// setFrontmatter sets top-level string fields of paddler.md's frontmatter,
// removing those set to "". Everything else, comments included, is kept.
func setFrontmatter(text string, fields []frontmatterField) (string, error) {
	front, charter, err := splitFrontmatter(text)
	if err != nil {
		return "", err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(front), &doc); err != nil {
		return "", fmt.Errorf("paddler.md frontmatter: %w", err)
	}
	root := &yaml.Node{Kind: yaml.MappingNode}
	if len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
		root = doc.Content[0]
	}
	changed := false
	for _, field := range fields {
		at := -1
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == field.Key {
				at = i
				break
			}
		}
		switch {
		case at < 0 && field.Value == "", at >= 0 && root.Content[at+1].Value == field.Value:
			continue
		case at < 0:
			value := &yaml.Node{}
			value.SetString(field.Value)
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: field.Key}, value)
		case field.Value == "":
			root.Content = append(root.Content[:at], root.Content[at+2:]...)
		default:
			// A trailing comment described the old value.
			value := &yaml.Node{}
			value.SetString(field.Value)
			root.Content[at+1] = value
		}
		changed = true
	}
	if !changed {
		return text, nil
	}
	var out strings.Builder
	out.WriteString("---\n")
	if len(root.Content) > 0 {
		enc := yaml.NewEncoder(&out)
		enc.SetIndent(2)
		if err := errors.Join(enc.Encode(root), enc.Close()); err != nil {
			return "", err
		}
	}
	out.WriteString("---\n" + charter)
	return out.String(), nil
}
