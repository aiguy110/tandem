package autotitle

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClean(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "  fix the login bug  ", "fix the login bug"},
		{"context blocks", "<system-reminder>\nbe nice\n</system-reminder>\n<env cwd=\"/x\">a</env>\nadd dark mode", "add dark mode"},
		{"tandem preamble", "## Tandem session\n\nYou are running inside Tandem.\n\nadd dark mode", "add dark mode"},
		{"hand-off", "# Hand-off\n\nContinue this work.\n\n## User\n\nexport billing csv\n\n## Assistant\n\ndone\n\n## User\n\nlater", "export billing csv"},
	}
	for _, tt := range tests {
		if got := Clean(tt.in); got != tt.want {
			t.Errorf("%s: Clean = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestInputClipsLongPrompts(t *testing.T) {
	in := Input("tandem", strings.Repeat("é", maxPromptRunes+50))
	body := strings.TrimPrefix(in, "project: tandem\nuser prompt:\n")
	if !strings.HasSuffix(body, " …") || utf8.RuneCountInString(strings.TrimSuffix(body, " …")) != maxPromptRunes {
		t.Fatalf("clipped body has %d runes", utf8.RuneCountInString(body))
	}
	if got := Input("tandem", "short"); got != "project: tandem\nuser prompt:\nshort" {
		t.Fatalf("Input = %q", got)
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Dark Mode Toggle\n", "dark-mode-toggle"},
		{"`fix-login-bug`.", "fix-login-bug"},
		{"slug: acp--ctx\nexplanation", "slug-acp-ctx"},
		{"browser-session-restore-flicker-fix", "browser-session-restore"},
		{"supercalifragilisticexpialidocious", "supercalifragilisticexpia"},
		{"a-b-c-d-e-f-g", ""},
		{"!!!", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := Normalize(tt.in); got != tt.want {
			t.Errorf("Normalize(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRelated(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"dark-mode-toggle", "dark-mode-fix", true},
		{"dark-mode-toggle", "billing-export", false},
		{"fix-2", "billing-2", false},
	}
	for _, tt := range tests {
		if got := Related(tt.a, tt.b); got != tt.want {
			t.Errorf("Related(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestProject(t *testing.T) {
	if got := Project("/home/u/Projects/tandem", "/x"); got != "tandem" {
		t.Errorf("repo project = %q", got)
	}
	if got := Project("", "/home/u/.tandem/worktrees/tandem/bohr-827"); got != "tandem" {
		t.Errorf("worktree project = %q", got)
	}
	if got := Project("", "/home/u/scratch"); got != "scratch" {
		t.Errorf("cwd project = %q", got)
	}
}
