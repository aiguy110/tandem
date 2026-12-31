// Package autotitle names sessions from their first prompt: a short kebab-case
// slug like a git branch name. The model is Tandem's fine-tuned slug model run
// locally (see Local) or the shared languageModel endpoint; both are driven
// through languagemodel.Completer with the instructions the model was trained
// on.
package autotitle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/languagemodel"
	"github.com/aiguy110/tandem/internal/modelcall"
)

// Instructions is the system prompt the slug model was fine-tuned with. Do not
// edit it without retraining: the local model's output depends on it verbatim.
const Instructions = "You name coding/chat agent sessions. Output ONLY a short lowercase kebab-case slug (1-4 words, <=25 chars) naming the session's topic, like a git branch name. Prefer concrete nouns/features; add -bug/fix- when it's a bug fix. Use short well-known abbreviations (ctx, ux, acp, omp). If the request is too generic to name, use <project>-main."

const (
	// maxPromptRunes bounds how much of the prompt the model sees; the model
	// was trained on prompts clipped to this length.
	maxPromptRunes = 700
	// MaxSlugLen bounds a title's length.
	MaxSlugLen   = 25
	maxSlugWords = 6
)

// ErrNoTitle reports a model reply that did not normalize to a usable slug.
var ErrNoTitle = errors.New("autotitle: model returned no usable title")

// Service turns a prompt into a slug with a Completer backend.
type Service struct {
	Backend languagemodel.Completer
}

// Title returns a normalized slug for prompt in project.
func (s Service) Title(ctx context.Context, project, prompt string) (string, error) {
	raw, err := s.Backend.Complete(modelcall.WithFeature(ctx, modelcall.FeatureTitles), Instructions, Input(project, prompt))
	if err != nil {
		return "", err
	}
	slug := Normalize(raw)
	if slug == "" {
		return "", ErrNoTitle
	}
	return slug, nil
}

// Input formats the model's user turn exactly as in training.
func Input(project, prompt string) string {
	return "project: " + project + "\nuser prompt:\n" + clip(Clean(prompt))
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxPromptRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxPromptRunes {
			return s[:i] + " …"
		}
		n++
	}
	return s
}

const (
	tandemPreamble = "## Tandem session\n\n"
	handoffHeading = "# Hand-off"
	handoffUser    = "\n## User\n\n"
)

// Clean reduces a first prompt to the user's own request: it drops leading
// XML-style context blocks and Tandem's session preamble, and for a hand-off
// prompt keeps only the first user message of the embedded transcript.
func Clean(prompt string) string {
	s := strings.TrimSpace(prompt)
	for range 6 {
		rest, ok := stripLeadingTagBlock(s)
		if !ok {
			break
		}
		s = rest
	}
	if strings.HasPrefix(s, tandemPreamble) {
		body := s[len(tandemPreamble):]
		if i := strings.Index(body, "\n\n"); i >= 0 {
			s = strings.TrimSpace(body[i+2:])
		}
	}
	if strings.HasPrefix(s, handoffHeading) {
		if i := strings.Index(s, handoffUser); i >= 0 {
			msg := s[i+len(handoffUser):]
			end := len(msg)
			for _, marker := range []string{"\n## Assistant", "\n## User", "\n----- END HAND-OFF TRANSCRIPT"} {
				if j := strings.Index(msg, marker); j >= 0 && j < end {
					end = j
				}
			}
			s = strings.TrimSpace(msg[:end])
		}
	}
	return s
}

// stripLeadingTagBlock removes a leading <name ...>...</name> block.
func stripLeadingTagBlock(s string) (string, bool) {
	if !strings.HasPrefix(s, "<") {
		return s, false
	}
	end := 1
	for end < len(s) && (isAlnum(s[end]) || s[end] == '-' || s[end] == '_') {
		end++
	}
	if end == 1 || !isLetter(s[1]) {
		return s, false
	}
	closing := "</" + s[1:end] + ">"
	i := strings.Index(s, closing)
	if i < 0 {
		return s, false
	}
	return strings.TrimSpace(s[i+len(closing):]), true
}

func isLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
func isAlnum(b byte) bool  { return isLetter(b) || (b >= '0' && b <= '9') }

// Project names the project the model sees: the repository's directory name,
// else the project segment of a Tandem worktree path, else the cwd's base name.
func Project(repo, cwd string) string {
	if repo != "" {
		return filepath.Base(repo)
	}
	if _, after, ok := strings.Cut(cwd, "/worktrees/"); ok {
		if project, _, ok := strings.Cut(after, "/"); ok && project != "" {
			return project
		}
	}
	return filepath.Base(cwd)
}

// Normalize coerces a model reply to a kebab-case slug of at most MaxSlugLen
// characters, or "" when nothing usable remains.
func Normalize(raw string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(raw), "\n")
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(line) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
			continue
		}
		dash = true
	}
	slug := b.String()
	for len(slug) > MaxSlugLen {
		i := strings.LastIndexByte(slug[:MaxSlugLen+1], '-')
		if i <= 0 {
			slug = strings.TrimRight(slug[:MaxSlugLen], "-")
			break
		}
		slug = slug[:i]
	}
	if slug == "" || strings.Count(slug, "-")+1 > maxSlugWords {
		return ""
	}
	return slug
}

// Related reports whether two slugs share a non-numeric word, i.e. a fresh
// title is a refinement of the current one rather than a new topic.
func Related(a, b string) bool {
	words := map[string]bool{}
	for _, w := range strings.Split(a, "-") {
		if w != "" && !numeric(w) {
			words[w] = true
		}
	}
	for _, w := range strings.Split(b, "-") {
		if words[w] {
			return true
		}
	}
	return false
}

func numeric(s string) bool {
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
