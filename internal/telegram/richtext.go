package telegram

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Agents write Markdown. A message that uses it is sent as a Telegram rich
// message, in Telegram's rich HTML rather than its own Markdown mode: that
// mode would act on HTML and fetch images an agent only meant to mention.

// Telegram's limits are 32768 characters, 500 blocks and 20 table columns.
const (
	richCharLimit   = 30000
	richBlockLimit  = 400
	richColumnLimit = 20
)

var markdown = goldmark.New(goldmark.WithExtensions(extension.Strikethrough, extension.Table, extension.TaskList))

// richText is a message whose Body is Markdown. Title and Footer are plain
// text around it, the title in bold.
type richText struct {
	Title, Body, Footer string
}

func (t richText) plain() string {
	var parts []string
	for _, s := range []string{t.Title, t.Body, t.Footer} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// richPart is one rich message, and the text to send if Telegram refuses it.
type richPart struct {
	html, plain string
}

// parts renders t as one or more rich messages. It returns nil when plain
// text shows t just as well, or when a single block is over a limit.
func (t richText) parts() []richPart {
	src := []byte(strings.TrimRight(t.Body, " \n"))
	doc := markdown.Parser().Parse(text.NewReader(src))
	if t.Title == "" && !formatted(doc, src) {
		return nil
	}
	var parts []richPart
	var out, plain strings.Builder
	chars, blocks := 0, 0
	add := func(html, text string, n int) bool {
		size := utf8.RuneCountInString(html)
		if size > richCharLimit || n > richBlockLimit {
			return false
		}
		if chars+size > richCharLimit || blocks+n > richBlockLimit {
			parts = append(parts, richPart{html: out.String(), plain: strings.TrimSpace(plain.String())})
			out.Reset()
			plain.Reset()
			chars, blocks = 0, 0
		}
		out.WriteString(html)
		plain.WriteString(text)
		chars += size
		blocks += n
		return true
	}
	if t.Title != "" {
		add("<p><b>"+html.EscapeString(t.Title)+"</b></p>", t.Title+"\n\n", 1)
	}
	start := 0
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		end := len(src)
		if next := n.NextSibling(); next != nil && next.Pos() >= start {
			// Positions can point past a block's marker.
			end = max(start, bytes.LastIndexByte(src[:next.Pos()], '\n')+1)
		}
		r := richRenderer{src: src}
		r.node(n)
		if r.tooWide || !add(r.out.String(), string(src[start:end]), r.blocks) {
			return nil
		}
		start = end
	}
	if t.Footer != "" {
		add("<p>"+html.EscapeString(t.Footer)+"</p>", "\n\n"+t.Footer, 1)
	}
	if out.Len() == 0 {
		return parts
	}
	return append(parts, richPart{html: out.String(), plain: strings.TrimSpace(plain.String())})
}

// formatted reports whether Markdown changes how src reads.
func formatted(doc ast.Node, src []byte) bool {
	if bytes.ContainsAny(src, "\\&") {
		return true // escapes and character references
	}
	found := false
	_ = ast.Walk(doc, func(n ast.Node, _ bool) (ast.WalkStatus, error) {
		switch n.(type) {
		case *ast.Document, *ast.Paragraph, *ast.Text, *ast.RawHTML, *ast.HTMLBlock:
			return ast.WalkContinue, nil
		}
		found = true
		return ast.WalkStop, nil
	})
	return found
}

type richRenderer struct {
	src     []byte
	out     strings.Builder
	blocks  int
	tooWide bool
}

func (r *richRenderer) text(s string) { r.out.WriteString(html.EscapeString(s)) }

func (r *richRenderer) children(n ast.Node) {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		r.node(c)
	}
}

func (r *richRenderer) wrap(open, close string, n ast.Node) {
	r.out.WriteString(open)
	r.children(n)
	r.out.WriteString(close)
}

func (r *richRenderer) lines(n ast.Node) string {
	return strings.TrimRight(string(n.Lines().Value(r.src)), "\n")
}

func (r *richRenderer) node(n ast.Node) {
	if n.Type() == ast.TypeBlock {
		r.blocks++
	}
	switch n := n.(type) {
	case *ast.Paragraph:
		r.wrap("<p>", "</p>", n)
	case *ast.Heading:
		r.wrap(fmt.Sprintf("<h%d>", n.Level), fmt.Sprintf("</h%d>", n.Level), n)
	case *ast.FencedCodeBlock:
		if lang := string(n.Language(r.src)); lang != "" {
			r.out.WriteString(`<pre><code class="language-` + html.EscapeString(lang) + `">`)
			r.text(r.lines(n))
			r.out.WriteString("</code></pre>")
			return
		}
		r.preformatted(n)
	case *ast.CodeBlock:
		r.preformatted(n)
	case *ast.ThematicBreak:
		r.out.WriteString("<hr/>")
	case *ast.Blockquote:
		r.wrap("<blockquote>", "</blockquote>", n)
	case *ast.List:
		switch {
		case !n.IsOrdered():
			r.wrap("<ul>", "</ul>", n)
		case n.Start != 1:
			r.wrap(fmt.Sprintf(`<ol start="%d">`, n.Start), "</ol>", n)
		default:
			r.wrap("<ol>", "</ol>", n)
		}
	case *ast.ListItem:
		r.wrap("<li>", "</li>", n)
	case *ast.HTMLBlock:
		// Shown as written: "<name>" is usually a placeholder.
		s := r.lines(n)
		if n.HasClosure() {
			s = strings.TrimPrefix(s+"\n"+strings.TrimRight(string(n.ClosureLine.Value(r.src)), "\n"), "\n")
		}
		r.out.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(s), "\n", "<br>") + "</p>")
	case *ast.LinkReferenceDefinition:
	case *extast.Table:
		r.wrap("<table bordered>", "</table>", n)
	case *extast.TableHeader:
		r.row(n, "th")
	case *extast.TableRow:
		r.row(n, "td")
	case *extast.TaskCheckBox:
		if n.IsChecked {
			r.out.WriteString(`<input type="checkbox" checked>`)
		} else {
			r.out.WriteString(`<input type="checkbox">`)
		}
	case *ast.Text:
		// Raw segments keep backslash escapes and character references.
		r.text(string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(n.Segment.Value(r.src))))))
		if n.SoftLineBreak() || n.HardLineBreak() {
			r.out.WriteString("<br>") // as in Tandem's own transcript
		}
	case *ast.String:
		r.text(string(n.Value))
	case *ast.CodeSpan:
		r.out.WriteString("<code>")
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if t, ok := c.(*ast.Text); ok {
				r.text(strings.ReplaceAll(string(t.Segment.Value(r.src)), "\n", " "))
			}
		}
		r.out.WriteString("</code>")
	case *ast.Emphasis:
		if n.Level >= 2 {
			r.wrap("<b>", "</b>", n)
		} else {
			r.wrap("<i>", "</i>", n)
		}
	case *extast.Strikethrough:
		r.wrap("<s>", "</s>", n)
	case *ast.Link:
		r.link(n, string(n.Destination))
	case *ast.Image:
		// A link, so that Telegram does not fetch it.
		r.link(n, string(n.Destination))
	case *ast.AutoLink:
		dest := string(n.URL(r.src))
		if n.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(strings.ToLower(dest), "mailto:") {
			dest = "mailto:" + dest
		}
		r.out.WriteString(`<a href="` + html.EscapeString(dest) + `">`)
		r.text(string(n.Label(r.src)))
		r.out.WriteString("</a>")
	case *ast.RawHTML:
		r.text(string(n.Segments.Value(r.src)))
	default:
		r.children(n)
	}
}

func (r *richRenderer) preformatted(n ast.Node) {
	r.out.WriteString("<pre>")
	r.text(r.lines(n))
	r.out.WriteString("</pre>")
}

func (r *richRenderer) row(n ast.Node, tag string) {
	if n.ChildCount() > richColumnLimit {
		r.tooWide = true
	}
	r.out.WriteString("<tr>")
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		align := ""
		if cell, ok := c.(*extast.TableCell); ok && cell.Alignment != extast.AlignNone {
			align = ` align="` + cell.Alignment.String() + `"`
		}
		r.wrap("<"+tag+align+">", "</"+tag+">", c)
	}
	r.out.WriteString("</tr>")
}

// link writes a link Telegram can open; any other destination, such as a
// file path, is shown after the label.
func (r *richRenderer) link(n ast.Node, dest string) {
	u, err := url.Parse(dest)
	web := err == nil && ((u.Scheme == "http" || u.Scheme == "https") && u.Host != "" || u.Scheme == "mailto" || u.Scheme == "tel")
	switch {
	case web && n.FirstChild() == nil:
		r.out.WriteString(`<a href="` + html.EscapeString(dest) + `">`)
		r.text(dest)
		r.out.WriteString("</a>")
	case web:
		r.wrap(`<a href="`+html.EscapeString(dest)+`">`, "</a>", n)
	default:
		r.children(n)
		if dest != "" {
			r.text(" (" + dest + ")")
		}
	}
}

// refusedRich reports whether Telegram rejected a rich message itself, so
// that plain text may still get through.
func refusedRich(err error) bool {
	return IsAPIError(err, http.StatusBadRequest, http.StatusNotFound)
}

// SendRich sends t, formatted when it uses Markdown, and returns every
// message sent. What Telegram refuses to format is sent as plain text.
func (c *Client) SendRich(ctx context.Context, chatID, topic int64, t richText, kb *Keyboard) ([]Message, error) {
	parts := t.parts()
	if parts == nil {
		return c.sendParts(ctx, chatID, topic, t.plain(), kb)
	}
	var sent []Message
	for i, part := range parts {
		params := map[string]any{"chat_id": chatID, "rich_message": map[string]string{"html": part.html}}
		if topic != 0 {
			params["message_thread_id"] = topic
		}
		var last *Keyboard
		if i == len(parts)-1 {
			last = kb
		}
		if last != nil {
			params["reply_markup"] = last
		}
		var msg Message
		err := c.call(ctx, "sendRichMessage", params, &msg)
		if err == nil {
			sent = append(sent, msg)
			continue
		}
		if !refusedRich(err) {
			return sent, err
		}
		slog.Warn("telegram refused a formatted message; sending plain text", "chat_id", chatID, "topic_id", topic, "part", i, "html_bytes", len(part.html), "error", err)
		plain, err := c.sendParts(ctx, chatID, topic, part.plain, last)
		sent = append(sent, plain...)
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// EditRich replaces a message with t and removes its keyboard.
func (c *Client) EditRich(ctx context.Context, chatID, messageID int64, t richText) error {
	if parts := t.parts(); len(parts) == 1 {
		err := c.call(ctx, "editMessageText", map[string]any{"chat_id": chatID, "message_id": messageID, "rich_message": map[string]string{"html": parts[0].html}}, nil)
		if !refusedRich(err) {
			return err
		}
		slog.Warn("telegram refused a formatted edit; using plain text", "chat_id", chatID, "message_id", messageID, "error", err)
	}
	return c.EditMessageText(ctx, chatID, messageID, t.plain(), nil)
}
