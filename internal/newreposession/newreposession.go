// Package newreposession parses the prompt references that spawn an agent,
// `@new-repo-session:` and `@new-paddler-session:`, and computes the
// repository and profile slugs they name (docs/agent-messaging.md, "Spawning
// agents from a prompt").
//
// References have the forms
//
//	@new-repo-session:<host>/<repo>[:<profile>][/<name>]
//	@new-paddler-session:<host>/<paddler>[/<name>]
//
// <host> is the same host label an `@session:` reference uses. <repo> and
// <profile> are slugs computed by RepoSlugs and ProfileSlugs on the host that
// spawns the agent; <paddler> is a standing paddler's slug there; <name> is
// the new agent's name.
package newreposession

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/aiguy110/tandem/internal/store"
)

// Prefix starts every new-repo-session reference; PaddlerPrefix every
// new-paddler-session reference.
const (
	Prefix        = "@new-repo-session:"
	PaddlerPrefix = "@new-paddler-session:"
)

// tokenPattern matches a complete reference. A reference starts a word: it is
// at the start of the text or follows whitespace or an opening bracket/quote.
var tokenPattern = regexp.MustCompile(`(^|[\s(\["'])(@new-repo-session:([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9][A-Za-z0-9._-]*)(?::([A-Za-z0-9][A-Za-z0-9-]*))?(?:/([A-Za-z0-9][A-Za-z0-9._-]*))?)`)

// paddlerPattern matches a complete new-paddler-session reference, starting a
// word like tokenPattern.
var paddlerPattern = regexp.MustCompile(`(^|[\s(\["'])(@new-paddler-session:([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9][A-Za-z0-9._-]*)()(?:/([A-Za-z0-9][A-Za-z0-9._-]*))?)`)

// Token is one reference found in prompt text: Paddler is set for a
// new-paddler-session reference, Repo (and Profile) for a new-repo-session one. Start and End are byte offsets
// of Raw in the text.
type Token struct {
	Raw     string
	Host    string
	Repo    string
	Profile string
	Paddler string
	Name    string
	Start   int
	End     int
}

// Key identifies a reference for de-duplication: the same text (ignoring
// case) names the same spawn.
func (t Token) Key() string { return strings.ToLower(t.Raw) }

// Parse returns every complete reference of either kind in text, in order. A
// trailing sentence period is not part of a reference.
func Parse(text string) []Token {
	var out []Token
	if strings.Contains(text, Prefix) {
		out = parse(text, tokenPattern, false)
	}
	if strings.Contains(text, PaddlerPrefix) {
		out = append(out, parse(text, paddlerPattern, true)...)
		sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	}
	return out
}

// Mentioned reports whether text may hold a reference: a cheap check before
// Parse.
func Mentioned(text string) bool {
	return strings.Contains(text, Prefix) || strings.Contains(text, PaddlerPrefix)
}

func parse(text string, pattern *regexp.Regexp, paddler bool) []Token {
	var out []Token
	for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[4], m[5]
		raw := text[start:end]
		trimmed := strings.TrimRight(raw, ".")
		end -= len(raw) - len(trimmed)
		raw = trimmed
		tok := Token{Raw: raw, Start: start, End: end}
		group := func(i int) string {
			if m[2*i] < 0 || m[2*i] >= end {
				return ""
			}
			return text[m[2*i]:min(m[2*i+1], end)]
		}
		tok.Host, tok.Repo, tok.Profile, tok.Name = group(3), group(4), group(5), group(6)
		if tok.Repo == "" {
			continue
		}
		if paddler {
			tok.Paddler, tok.Repo = tok.Repo, ""
		}
		out = append(out, tok)
	}
	return out
}

// Contains reports whether text has at least one complete reference.
func Contains(text string) bool {
	return Mentioned(text) && len(Parse(text)) > 0
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slug lowercases s and collapses every run of characters other than [a-z0-9]
// to one '-', trimming leading and trailing dashes.
func Slug(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// ProfileSlugs maps each profile ID to its slug: Slug(name), or "profile" for
// a name with no slug characters. Profiles whose slugs collide all get the
// first four characters of their ID (after "prof-") appended.
func ProfileSlugs(profiles []store.Profile) map[string]string {
	base := make(map[string]string, len(profiles))
	count := map[string]int{}
	for _, p := range profiles {
		s := Slug(p.Name)
		if s == "" {
			s = "profile"
		}
		base[p.ID] = s
		count[s]++
	}
	out := make(map[string]string, len(profiles))
	for _, p := range profiles {
		s := base[p.ID]
		if count[s] > 1 {
			suffix := Slug(strings.TrimPrefix(p.ID, "prof-"))
			if len(suffix) > 4 {
				suffix = suffix[:4]
			}
			if suffix != "" {
				s += "-" + suffix
			}
		}
		out[p.ID] = s
	}
	return out
}

// RepoSlugs maps each repository path to its slug: the folder name, or, where
// folder names collide, the shortest run of trailing path components (joined
// with '.') that tells the colliding paths apart. Characters outside the
// reference grammar become '-'.
func RepoSlugs(paths []string) map[string]string {
	parts := make(map[string][]string, len(paths))
	for _, p := range paths {
		var comps []string
		for _, c := range strings.Split(filepath.ToSlash(filepath.Clean(p)), "/") {
			if c = repoComponent(c); c != "" {
				comps = append(comps, c)
			}
		}
		if len(comps) == 0 {
			comps = []string{"repo"}
		}
		parts[p] = comps
	}
	slug := func(p string, depth int) string {
		comps := parts[p]
		if depth > len(comps) {
			depth = len(comps)
		}
		return strings.Join(comps[len(comps)-depth:], ".")
	}
	out := make(map[string]string, len(paths))
	pending := append([]string(nil), paths...)
	sort.Strings(pending)
	for depth := 1; len(pending) > 0; depth++ {
		groups := map[string][]string{}
		for _, p := range pending {
			key := strings.ToLower(slug(p, depth))
			groups[key] = append(groups[key], p)
		}
		pending = pending[:0]
		for _, group := range groups {
			exhausted := true
			for _, p := range group {
				if depth < len(parts[p]) {
					exhausted = false
				}
			}
			if len(group) == 1 || exhausted {
				for _, p := range group {
					out[p] = slug(p, depth)
				}
				continue
			}
			pending = append(pending, group...)
		}
		sort.Strings(pending)
	}
	return out
}

var nonRepoChar = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// repoComponent makes one path component fit the reference grammar. Dots are
// replaced too, since they join components in a disambiguated slug.
func repoComponent(c string) string {
	return strings.Trim(nonRepoChar.ReplaceAllString(c, "-"), "-_")
}
