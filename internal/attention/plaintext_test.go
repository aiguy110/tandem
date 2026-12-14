package attention

import (
	"strings"
	"testing"
)

func TestCardSummaryDropsMarkdownSyntax(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"emphasis", "This is a **test request** from _tandem-dev_.", "This is a test request from tandem-dev."},
		{"code span keeps literal stars", "Run `a**b` now.", "Run a**b now."},
		{"link label, url dropped", "See [the PR](https://example.com/pr/1) and <https://x.dev>.", "See the PR and https://x.dev."},
		{"image alt", "Screenshot: ![rail card](/a.png).", "Screenshot: rail card."},
		{"escapes and identifiers", `Not \*bold\*, snake_case_name stays.`, "Not *bold*, snake_case_name stays."},
		{"blocks joined", "# Kit actions\n\n- add `exhibit action`\n- add MCP\n\n```sh\nrm -rf /\n```\nOK?", "Kit actions add exhibit action add MCP OK?"},
		{"raw html dropped", "Approve <b>now</b>.", "Approve now."},
		{"entities", "Fish &amp; chips &#33;", "Fish & chips !"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cardText(plainText(tc.in), MessageLimit); got != tc.want {
				t.Fatalf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCardSummaryCutsAfterParsing(t *testing.T) {
	// Cutting the raw text first would leave an unclosed "**" on the card.
	long := "**" + strings.TrimSpace(strings.Repeat("decision needed on the kit actions surface ", 6)) + "**"
	got := cardText(plainText(long), MessageLimit)
	if strings.Contains(got, "*") || !strings.HasSuffix(got, "…") {
		t.Fatalf("summary = %q", got)
	}
}
