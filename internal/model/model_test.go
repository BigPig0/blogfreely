package model

import "testing"

func TestPostPath(t *testing.T) {
	p := &Post{
		ID: 42, BlogAlias: "demo", Status: "published",
		PublishedAt: "2026-02-03T04:05:06Z", CreatedAt: "2025-01-02T03:04:05Z",
	}
	if got, want := p.Path(), "/demo/2026/02/03/42"; got != want {
		t.Fatalf("Path() = %q, want %q", got, want)
	}

	// Dates are normalised to UTC and fall back to the creation date for
	// drafts or rows that were never published.
	p.PublishedAt = "2026-02-03T23:30:00-05:00"
	if got, want := p.Path(), "/demo/2026/02/04/42"; got != want {
		t.Fatalf("timezone Path() = %q, want %q", got, want)
	}
	p.PublishedAt = ""
	if got, want := p.Path(), "/demo/2025/01/02/42"; got != want {
		t.Fatalf("draft Path() = %q, want %q", got, want)
	}
	p.CreatedAt = "not a timestamp"
	if got, want := p.Path(), "/demo/1970/01/01/42"; got != want {
		t.Fatalf("fallback Path() = %q, want %q", got, want)
	}
	var nilPost *Post
	if got := nilPost.Path(); got != "" {
		t.Fatalf("nil Path() = %q, want empty", got)
	}
}

func TestCommentPostPath(t *testing.T) {
	c := &Comment{
		PostID: 7, BlogAlias: "demo",
		PostPublishedAt: "2026-02-03T04:05:06Z", PostCreatedAt: "2025-01-02T03:04:05Z",
	}
	if got, want := c.PostPath(), "/demo/2026/02/03/7"; got != want {
		t.Fatalf("PostPath() = %q, want %q", got, want)
	}
}
