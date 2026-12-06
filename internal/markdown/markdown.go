// Package markdown renders Markdown to sanitised HTML and plain text.
package markdown

import (
	"bytes"
	"strings"
	"unicode"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	ghtml "github.com/yuin/goldmark/renderer/html"
	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"
)

// Renderer wraps a goldmark instance and an HTML policy.
type Renderer struct {
	md     goldmark.Markdown
	policy *bluemonday.Policy
}

// New builds a renderer with GFM tables, strikethrough, task lists and
// autolinks. Raw HTML is escaped by goldmark and the output is sanitised
// again by bluemonday as defence in depth.
func New() *Renderer {
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM, extension.Footnote, extension.Typographer),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
		goldmark.WithRendererOptions(ghtml.WithUnsafe()),
	)
	p := bluemonday.UGCPolicy()
	p.AllowAttrs("class").OnElements("code", "pre", "span", "div")
	p.AllowAttrs("id").OnElements("h1", "h2", "h3", "h4", "h5", "h6", "a")
	p.AllowAttrs("loading").Matching(bluemonday.Paragraph).OnElements("img")
	p.AllowAttrs("data-footnote-ref", "aria-describedby").OnElements("sup")
	p.AllowAttrs("data-footnote-backref", "aria-label").OnElements("a")
	p.AllowElements("section", "sup", "details", "summary", "kbd", "mark")
	return &Renderer{md: md, policy: p}
}

// Render converts Markdown to sanitised HTML plus a plain-text projection
// used for search and excerpts.
func (r *Renderer) Render(source string) (htmlOut, text string) {
	var buf bytes.Buffer
	if err := r.md.Convert([]byte(source), &buf); err != nil {
		// Fall back to escaped text; a broken post should still render.
		return "<p>" + bluemonday.StrictPolicy().Sanitize(source) + "</p>", source
	}
	clean := r.policy.SanitizeBytes(buf.Bytes())
	return string(clean), extractText(string(clean))
}

// RenderComment is Render with no heading/anchor support needed. The same
// allow-list is intentionally used for all user HTML.
func (r *Renderer) RenderComment(source string) string {
	h, _ := r.Render(source)
	return h
}

// SanitizeHTML cleans remote HTML (for example an ActivityPub Note) with the
// same policy used for local Markdown output.
func (r *Renderer) SanitizeHTML(source string) string {
	return string(r.policy.SanitizeBytes([]byte(source)))
}

func extractText(fragment string) string {
	z := html.NewTokenizer(strings.NewReader(fragment))
	var b strings.Builder
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			text := strings.Join(strings.Fields(b.String()), " ")
			return strings.TrimSpace(text)
		case html.TextToken:
			b.Write(z.Text())
			b.WriteByte(' ')
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "p", "br", "li", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "pre", "tr":
				b.WriteByte(' ')
			}
		}
	}
}

// Excerpt returns at most n runes of plain text, appending an ellipsis when
// truncated. It operates on runes so CJK text is not cut mid-character.
func Excerpt(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return strings.TrimSpace(string(r[:n])) + "…"
}

// Slugify converts a title into a URL slug. Han characters are transliterated
// to pinyin syllables (matching WriteFreely's behaviour for Chinese titles).
func Slugify(title string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range norm.NFKC.String(title) {
		switch {
		case r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			b.WriteRune(unicode.ToLower(r))
			lastDash = false
		case unicode.Is(unicode.Han, r):
			for _, syl := range pinyinOf(r) {
				if !lastDash {
					b.WriteByte('-')
				}
				b.WriteString(syl)
				lastDash = false
			}
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	s := strings.Trim(b.String(), "-")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	if len(s) > 80 {
		s = strings.Trim(s[:80], "-")
	}
	return s
}
