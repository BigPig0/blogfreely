package app

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"blogfreely/internal/model"
)

func TestSEOEndpointsAndStructuredData(t *testing.T) {
	site := newTestSite(t)
	user := site.bootstrap(t)
	if err := site.store.SetSetting("site_logo", "/media/logo.png"); err != nil {
		t.Fatal(err)
	}
	blogs, err := site.store.BlogsByOwner(user.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]

	makePost := func(slug, title, summary, publishedAt, bodyHTML string) *model.Post {
		p := &model.Post{
			BlogID: blog.ID, AuthorID: user.ID, Slug: slug, Title: title, Summary: summary,
			ContentMD: bodyHTML, ContentHTML: bodyHTML, ContentText: "第一篇文章正文 示例内容",
			Status: "published", PublishedAt: publishedAt,
		}
		id, err := site.store.CreatePost(p)
		if err != nil {
			t.Fatal(err)
		}
		p.ID = id
		p.BlogAlias = blog.Username
		return p
	}
	p1 := makePost("first", "第一篇文章", "第一篇摘要", "2026-01-01T00:00:00Z",
		`<p>第一篇正文</p><img src="/media/pic1.png" alt="one">`)
	p2 := makePost("second", "第二篇文章", "第二篇摘要", "2026-01-03T00:00:00Z",
		`<p>第二篇正文</p><img src="/media/pic2.png" alt="two">`)
	for _, p := range []*model.Post{p1, p2} {
		if err := site.store.SetPostTags(p.ID, []string{"Go语言", "SEO"}); err != nil {
			t.Fatal(err)
		}
	}

	// robots.txt allows search/AI crawlers and blocks private/thin paths.
	resp, robots := site.get(t, "/robots.txt")
	if resp.StatusCode != 200 {
		t.Fatalf("robots status = %d", resp.StatusCode)
	}
	for _, want := range []string{
		"User-agent: Googlebot", "User-agent: Bingbot", "User-agent: OAI-SearchBot",
		"User-agent: Claude-SearchBot", "User-agent: PerplexityBot", "User-agent: *",
		"Disallow: /admin/", "Disallow: /me/", "Disallow: /*/search",
		"LLMs-Txt: http://example.test/llms.txt", "Sitemap: http://example.test/sitemap.xml",
	} {
		if !strings.Contains(robots, want) {
			t.Errorf("robots.txt missing %q", want)
		}
	}
	if strings.Contains(robots, "Disallow: /me\n") {
		t.Error("robots.txt Disallow /me would also block /media")
	}

	// llms.txt exposes the site, blogs, recent posts and feed/sitemap links.
	resp, llms := site.get(t, "/llms.txt")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("llms.txt status = %d type = %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, want := range []string{
		"# Test Site", "> A single-binary blog", blog.Name(),
		"http://example.test/" + blog.Username + "/", p1.Title, p2.Title,
		"http://example.test" + p2.Path(), "第二篇摘要", "/feed.xml", "/sitemap.xml",
	} {
		if !strings.Contains(llms, want) {
			t.Errorf("llms.txt missing %q", want)
		}
	}

	// Home carries WebSite + SearchAction JSON-LD.
	resp, home := site.get(t, "/")
	if resp.StatusCode != 200 {
		t.Fatalf("home status = %d", resp.StatusCode)
	}
	for _, want := range []string{
		`<script type="application/ld+json">`, `"@type":"WebSite"`, `"@type":"SearchAction"`,
		`"urlTemplate":"http://example.test/search?q={search_term_string}"`,
		`"@type":"Organization"`, `"logo":{"@type":"ImageObject","url":"http://example.test/media/logo.png"}`,
	} {
		if !strings.Contains(home, want) {
			t.Errorf("home page missing %q", want)
		}
	}

	// Blog page carries Blog + ItemList JSON-LD.
	resp, blogBody := site.get(t, "/"+blog.Username+"/")
	if resp.StatusCode != 200 {
		t.Fatalf("blog status = %d", resp.StatusCode)
	}
	for _, want := range []string{`"@type":"Blog"`, `"@type":"ItemList"`, p2.Title, p1.Title} {
		if !strings.Contains(blogBody, want) {
			t.Errorf("blog page missing %q", want)
		}
	}
	if !strings.Contains(blogBody, `href="/`+blog.Username+`/feed.xml"`) {
		t.Error("blog page lacks its own RSS autodiscovery link")
	}

	// Post page carries enriched BlogPosting + BreadcrumbList, robots hints,
	// related posts and previous/next navigation.
	resp, postBody := site.get(t, p2.Path())
	if resp.StatusCode != 200 {
		t.Fatalf("post status = %d: %s", resp.StatusCode, postBody)
	}
	for _, want := range []string{
		`<meta name="robots" content="index,follow,max-image-preview:large,max-snippet:-1,max-video-preview:-1">`,
		`"@type":"BlogPosting"`, `"@type":"BreadcrumbList"`,
		`"image":"http://example.test/media/pic2.png"`,
		`"keywords":"Go语言, SEO"`, `"inLanguage":"zh-CN"`,
		`"isPartOf":{"@id":"http://example.test/` + blog.Username + `/#blog"`,
		`"url":"http://example.test/` + blog.Username + `/"`,
		`"wordCount":`, `"articleSection":"Test Site"`,
		p1.Path(), "第一篇文章",
	} {
		if !strings.Contains(postBody, want) {
			t.Errorf("post page missing %q", want)
		}
	}

	// Sitemap has RFC3339 lastmod, post images and tag pages.
	resp, sitemap := site.get(t, "/sitemap.xml")
	if resp.StatusCode != 200 {
		t.Fatalf("sitemap status = %d", resp.StatusCode)
	}
	for _, want := range []string{
		`xmlns:image="http://www.google.com/schemas/sitemap-image/1.1"`,
		`<image:loc>http://example.test/media/pic2.png</image:loc>`,
		`<loc>http://example.test/` + blog.Username + `/2026/01/03/` + strconv.FormatInt(p2.ID, 10) + `</loc>`,
		`<loc>http://example.test/tags/`,
	} {
		if !strings.Contains(sitemap, want) {
			t.Errorf("sitemap missing %q", want)
		}
	}
	if !regexp.MustCompile(`<lastmod>\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ</lastmod>`).MatchString(sitemap) {
		t.Error("sitemap lastmod is not ISO 8601")
	}

	// Feeds add language, channel image and dc:creator.
	for _, path := range []string{"/feed.xml", "/" + blog.Username + "/feed.xml"} {
		resp, feed := site.get(t, path)
		if resp.StatusCode != 200 {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
		for _, want := range []string{
			`xmlns:dc="http://purl.org/dc/elements/1.1/"`, `<language>zh-CN</language>`,
			`<image><url>http://example.test/media/logo.png</url>`,
			`<dc:creator>Test Site</dc:creator>`,
		} {
			if !strings.Contains(feed, want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
	}

	// Search pages are noindex but still follow links.
	for _, path := range []string{"/search?q=test", "/" + blog.Username + "/search?q=test"} {
		_, body := site.get(t, path)
		if !strings.Contains(body, `<meta name="robots" content="noindex,follow">`) {
			t.Errorf("%s is missing noindex robots meta", path)
		}
	}

	// IndexNow key is persisted and served at /<key>.txt.
	key := site.store.Setting("indexnow_key", "")
	if !validIndexNowKey(key) {
		t.Fatalf("indexnow_key = %q, want a valid key", key)
	}
	resp, keyBody := site.get(t, "/"+key+".txt")
	if resp.StatusCode != 200 || strings.TrimSpace(keyBody) != key {
		t.Fatalf("indexnow key file status = %d body = %q", resp.StatusCode, keyBody)
	}
}
