package app

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"blogfreely/internal/model"
	"blogfreely/internal/security"
	"blogfreely/internal/store"
)

func TestSearchPaginationHTTP(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatalf("blogs: %v", err)
	}
	blog := blogs[0]
	for i := 0; i < 25; i++ {
		p := &model.Post{
			BlogID: blog.ID, AuthorID: user.ID,
			Slug: fmt.Sprintf("search-%02d", i), Title: fmt.Sprintf("Search %02d", i),
			ContentHTML: "<p>分页 body</p>",
			ContentText: fmt.Sprintf("分页 测试 正文 %d", i),
			Status:      "published",
			PublishedAt: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339),
		}
		if _, err := site.store.CreatePost(p); err != nil {
			t.Fatal(err)
		}
	}
	client := freshClient()
	q := url.QueryEscape("分页")

	resp, body := getWith(t, client, site.server.URL+"/search?q="+q, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search status = %d", resp.StatusCode)
	}
	if n := strings.Count(body, `<article class="search-result">`); n != 20 {
		t.Fatalf("first page results = %d, want 20", n)
	}
	if !strings.Contains(body, "找到 25 条") {
		t.Fatal("total match count is missing")
	}
	if !strings.Contains(body, "page=2") {
		t.Fatal("missing next page link")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("search Cache-Control = %q", cc)
	}

	_, body = getWith(t, client, site.server.URL+"/search?q="+q+"&page=2", nil)
	if n := strings.Count(body, `<article class="search-result">`); n != 5 {
		t.Fatalf("second page results = %d, want 5", n)
	}
	if !strings.Contains(body, "Search 00") {
		t.Fatal("oldest post is missing from the last page")
	}
	// A page number past the end clamps to the last page instead of an empty list.
	_, body = getWith(t, client, site.server.URL+"/search?q="+q+"&page=99", nil)
	if n := strings.Count(body, `<article class="search-result">`); n != 5 {
		t.Fatalf("out-of-range page results = %d, want 5", n)
	}
	if !strings.Contains(body, "2 / 2") {
		t.Fatal("out-of-range page was not clamped in pagination")
	}

	blogBase := site.server.URL + "/" + blog.Username + "/search?q=" + q
	_, body = getWith(t, client, blogBase, nil)
	if n := strings.Count(body, `<article class="search-result">`); n != 20 {
		t.Fatalf("blog search first page results = %d, want 20", n)
	}
	if !strings.Contains(body, "找到 25 条") || !strings.Contains(body, "page=2") {
		t.Fatal("blog search pagination is incomplete")
	}
	_, body = getWith(t, client, blogBase+"&page=2", nil)
	if n := strings.Count(body, `<article class="search-result">`); n != 5 {
		t.Fatalf("blog search second page results = %d, want 5", n)
	}

	long := strings.Repeat("a", store.SearchMaxQueryRunes+1)
	resp, body = getWith(t, client, site.server.URL+"/search?q="+long, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("long query status = %d", resp.StatusCode)
	}
	if strings.Contains(body, `<article class="search-result">`) {
		t.Fatal("over-long query returned results")
	}
	if !strings.Contains(body, "搜索关键词过长") {
		t.Fatal("over-long query error message is missing")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("long query Cache-Control = %q", cc)
	}
}

func TestProfileSessionManagementHTTP(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	site.login(t)

	base, err := url.Parse(site.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var currentHash string
	for _, c := range site.client.Jar.Cookies(base) {
		if c.Name == sessionCookie {
			currentHash = security.TokenHash(c.Value)
		}
	}
	if currentHash == "" {
		t.Fatal("login did not set a session cookie")
	}

	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	extraHash := security.TokenHash("other-device-token")
	if err := site.store.CreateSession(&model.Session{
		TokenHash: extraHash, UserID: user.ID, CSRFToken: "csrf-extra",
		IP: "203.0.113.9", UserAgent: "OtherDevice/1.0", ExpiresAt: future,
	}); err != nil {
		t.Fatal(err)
	}

	resp, body := site.get(t, "/me/profile")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("profile status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, "OtherDevice/1.0") || !strings.Contains(body, "/me/profile/sessions/delete") {
		t.Fatal("profile does not list the other session")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("profile Cache-Control = %q", cc)
	}

	csrf := site.csrfFrom(t, "/me/profile")
	resp, _ = site.postForm(t, "/me/profile/sessions/delete", url.Values{
		"csrf": {csrf}, "token": {extraHash},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke session status = %d", resp.StatusCode)
	}
	if sessions, _ := site.store.ListSessions(user.ID); !sessionMissing(sessions, extraHash) {
		t.Fatalf("revoked session is still listed: %d sessions", len(sessions))
	}

	// The current device must be signed out through logout, not this form.
	resp, _ = site.postForm(t, "/me/profile/sessions/delete", url.Values{
		"csrf": {csrf}, "token": {currentHash},
	})
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=error.bad_request") {
		t.Fatalf("revoking current session redirect = %q", loc)
	}
	if resp, _ := site.get(t, "/me/profile"); resp.StatusCode != http.StatusOK {
		t.Fatalf("current session was dropped: status %d", resp.StatusCode)
	}

	for i := 0; i < 2; i++ {
		hash := security.TokenHash(fmt.Sprintf("other-device-%d", i))
		if err := site.store.CreateSession(&model.Session{
			TokenHash: hash, UserID: user.ID, CSRFToken: "csrf-" + hash,
			IP: "203.0.113.10", UserAgent: fmt.Sprintf("OtherDevice/%d", i), ExpiresAt: future,
		}); err != nil {
			t.Fatal(err)
		}
	}
	csrf = site.csrfFrom(t, "/me/profile")
	resp, _ = site.postForm(t, "/me/profile/sessions/revoke-others", url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke others status = %d", resp.StatusCode)
	}
	sessions, err := site.store.ListSessions(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].TokenHash != currentHash {
		t.Fatalf("sessions after revoke-others = %d", len(sessions))
	}
	if resp, _ := site.get(t, "/me/profile"); resp.StatusCode != http.StatusOK {
		t.Fatalf("current session was dropped by revoke-others: status %d", resp.StatusCode)
	}
}

func sessionMissing(sessions []*model.Session, hash string) bool {
	for _, s := range sessions {
		if s.TokenHash == hash {
			return false
		}
	}
	return true
}
