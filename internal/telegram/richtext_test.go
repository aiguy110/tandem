package telegram

import (
	"strings"
	"testing"
)

func TestRichTextRendersAgentMarkdown(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"attention request", "Reply **go** to approve.\n\n**I'll do:**\n- Remove `a_b.service`.\n- Delete `~/.x`",
			"<p>Reply <b>go</b> to approve.</p><p><b>I&#39;ll do:</b></p><ul><li>Remove <code>a_b.service</code>.</li><li>Delete <code>~/.x</code></li></ul>"},
		{"line breaks", "*a*\nb", "<p><i>a</i><br>b</p>"},
		{"placeholder is not a tag", "**run** cp <file> <tg-button>x</tg-button>", "<p><b>run</b> cp &lt;file&gt; &lt;tg-button&gt;x&lt;/tg-button&gt;</p>"},
		{"html block", "# H\n\n<div>\na & b\n</div>", "<h1>H</h1><p>&lt;div&gt;<br>a &amp; b<br>&lt;/div&gt;</p>"},
		{"code", "```go\nif a < b {\n\n}\n```", "<pre><code class=\"language-go\">if a &lt; b {\n\n}</code></pre>"},
		{"unclosed code", "```\nx", "<pre>x</pre>"},
		{"image becomes a link", "![logo](https://x.io/a.png?b=1&c=2)", `<p><a href="https://x.io/a.png?b=1&amp;c=2">logo</a></p>`},
		{"file link", "[plan](docs/plan.md) [x](javascript:alert)", "<p>plan (docs/plan.md) x (javascript:alert)</p>"},
		{"table", "| a | b |\n|--|:-:|\n| 1 | `2` |", `<table bordered><tr><th>a</th><th align="center">b</th></tr><tr><td>1</td><td align="center"><code>2</code></td></tr></table>`},
		{"tasks and nesting", "3. [x] ~~a~~\n   - b", `<ol start="3"><li><input type="checkbox" checked><s>a</s><ul><li>b</li></ul></li></ol>`},
		{"escapes", `a \*b\* &amp; c`, "<p>a *b* &amp; c</p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := richText{Body: tc.src}.parts()
			if len(parts) != 1 || parts[0].html != tc.want {
				t.Fatalf("got  %+v\nwant %s", parts, tc.want)
			}
			if parts[0].plain != tc.src {
				t.Fatalf("plain fallback = %q", parts[0].plain)
			}
		})
	}
	for _, src := range []string{"", "hello there", "snake_case_name, 2 * 3 * 4\nnext <name>"} {
		if parts := (richText{Body: src}).parts(); parts != nil {
			t.Fatalf("%q needs no formatting, got %+v", src, parts)
		}
	}
}

func TestRichTextSplitsAtBlocks(t *testing.T) {
	body := strings.Repeat("**p** "+strings.Repeat("x", 990)+"\n\n", 70)
	parts := richText{Title: "T", Body: body, Footer: "F"}.parts()
	if len(parts) != 3 {
		t.Fatalf("%d parts", len(parts))
	}
	var plain []string
	for _, p := range parts {
		if len(p.html) > richCharLimit || strings.Count(p.html, "<p>") != strings.Count(p.html, "</p>") {
			t.Fatalf("bad part of %d bytes", len(p.html))
		}
		plain = append(plain, p.plain)
	}
	if got := strings.Join(plain, "\n\n"); got != "T\n\n"+strings.TrimSpace(body)+"\n\nF" {
		t.Fatal("plain fallbacks lose or repeat text")
	}
	if parts := (richText{Body: "```\n" + strings.Repeat("x\n", richCharLimit) + "```"}).parts(); parts != nil {
		t.Fatalf("oversized block gave %d rich parts; want plain text", len(parts))
	}
}

func TestSendRichFallsBackToPlainText(t *testing.T) {
	f := newTelegramFixture(t, true, Options{})
	kb := &Keyboard{InlineKeyboard: [][]Button{{{Text: "Yes", CallbackData: "a"}}}}
	text := richText{Title: "Ship?", Body: "Reply **go**."}
	if _, err := f.client.SendRich(f.ctx, 5, 7, text, kb); err != nil {
		t.Fatal(err)
	}
	if got := f.api.lastSent(t); got.method != "sendRichMessage" || got.ChatID != 5 || got.Topic != 7 || got.Keyboard == nil || got.Rich.HTML != "<p><b>Ship?</b></p><p>Reply <b>go</b>.</p>" {
		t.Fatalf("sent %+v", got)
	}
	f.api.refuseRich = true
	sent, err := f.client.SendRich(f.ctx, 5, 7, text, kb)
	if err != nil || len(sent) != 1 {
		t.Fatal(sent, err)
	}
	if got := f.api.lastSent(t); got.method != "sendMessage" || got.Topic != 7 || got.Keyboard == nil || got.Text != "Ship?\n\nReply **go**." {
		t.Fatalf("fallback %+v", got)
	}
}
