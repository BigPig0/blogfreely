package markdown

import (
	"strings"
	"testing"
)

func TestRenderSanitizesUnsafeHTML(t *testing.T) {
	r := New()
	html, text := r.Render(`# Title

<script>alert(1)</script>

<img src=x onerror="alert(1)">

[link](javascript:alert(1))

**bold** text`)
	for _, bad := range []string{"<script", "onerror", "javascript:"} {
		if strings.Contains(html, bad) {
			t.Fatalf("sanitized output contains %q: %s", bad, html)
		}
	}
	if !strings.Contains(html, "<strong>bold</strong>") {
		t.Fatalf("markdown was not rendered: %s", html)
	}
	if !strings.Contains(text, "Title") || !strings.Contains(text, "bold") {
		t.Fatalf("text projection = %q", text)
	}
}

func TestSanitizeRemoteHTML(t *testing.T) {
	r := New()
	clean := r.SanitizeHTML(`<p>Hello <a href="https://example.com" onclick="x()">link</a></p><iframe src="https://evil"></iframe>`)
	if strings.Contains(clean, "onclick") || strings.Contains(clean, "iframe") {
		t.Fatalf("remote HTML was not sanitized: %s", clean)
	}
	if !strings.Contains(clean, "https://example.com") {
		t.Fatalf("safe link was removed: %s", clean)
	}
}

func TestExcerptCountsRunes(t *testing.T) {
	if got := Excerpt("one   two\nthree", 100); got != "one two three" {
		t.Fatalf("Excerpt = %q", got)
	}
	got := Excerpt("你好世界", 2)
	if got != "你好…" {
		t.Fatalf("Excerpt = %q", got)
	}
}

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Hello, World!":   "hello-world",
		"  spaced  out  ": "spaced-out",
		"中文标题":            "zhong-wen-biao-ti",
		"Go 1.22":         "go-1-22",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}
