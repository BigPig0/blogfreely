package app

import (
	"html"
	"net/http"
	"strings"
	"time"

	"blogfreely/internal/model"
)

func (a *App) siteFeed(w http.ResponseWriter, r *http.Request) {
	posts, err := a.store.ListPosts(0, "published", 0, 0, 30)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	a.writeFeed(w, r, a.siteName(), a.siteDescription(), a.abs("/feed.xml"), a.abs("/"), a.defaultLang(), posts)
}

func (a *App) blogFeed(w http.ResponseWriter, r *http.Request) {
	blog, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	posts, _ := a.store.ListPosts(blog.ID, "published", 0, 0, 30)
	lang := blog.Language
	if lang == "" {
		lang = a.defaultLang()
	}
	a.writeFeed(w, r, blog.Name(), blog.Description, a.abs("/"+blog.Username+"/feed/"),
		a.abs("/"+blog.Username+"/"), lang, posts)
}

func (a *App) writeFeed(w http.ResponseWriter, r *http.Request, title, desc, self, link, lang string, posts []*model.Post) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:dc="http://purl.org/dc/elements/1.1/">` + "\n")
	b.WriteString("<channel>\n")
	b.WriteString("<title>" + xmlEscape(title) + "</title>\n")
	b.WriteString("<link>" + xmlEscape(link) + "</link>\n")
	b.WriteString("<description>" + xmlEscape(desc) + "</description>\n")
	if lang != "" {
		b.WriteString("<language>" + xmlEscape(lang) + "</language>\n")
	}
	b.WriteString(`<atom:link href="` + xmlEscape(self) + `" rel="self" type="application/rss+xml"/>` + "\n")
	if logo := a.absoluteAssetURL(a.siteLogo()); logo != "" {
		b.WriteString("<image><url>" + xmlEscape(logo) + "</url><title>" + xmlEscape(title) +
			"</title><link>" + xmlEscape(link) + "</link></image>\n")
	}
	last := time.Time{}
	for _, p := range posts {
		if t := parseTS(p.UpdatedAt); t.After(last) {
			last = t
		}
	}
	if !last.IsZero() {
		b.WriteString("<lastBuildDate>" + last.Format(time.RFC1123Z) + "</lastBuildDate>\n")
	}
	for _, p := range posts {
		url := a.abs(p.Path())
		pub := parseTS(p.PublishedAt)
		if pub.IsZero() {
			pub = parseTS(p.CreatedAt)
		}
		b.WriteString("<item>\n")
		b.WriteString("<title>" + xmlEscape(p.Title) + "</title>\n")
		b.WriteString("<link>" + xmlEscape(url) + "</link>\n")
		b.WriteString(`<guid isPermaLink="true">` + xmlEscape(url) + "</guid>\n")
		if !pub.IsZero() {
			b.WriteString("<pubDate>" + pub.Format(time.RFC1123Z) + "</pubDate>\n")
		}
		summary := p.Summary
		if summary == "" {
			summary = excerptRunes(p.ContentText, 300)
		}
		b.WriteString("<description>" + xmlEscape(summary) + "</description>\n")
		if author := p.AuthorName; author != "" {
			b.WriteString("<dc:creator>" + xmlEscape(author) + "</dc:creator>\n")
		}
		b.WriteString("<content:encoded>" + cdata(p.ContentHTML) + "</content:encoded>\n")
		for _, tag := range p.Tags {
			b.WriteString("<category>" + xmlEscape(tag) + "</category>\n")
		}
		b.WriteString("</item>\n")
	}
	b.WriteString("</channel>\n</rss>\n")
	body := []byte(b.String())
	etag := contentETag(body)
	h := w.Header()
	h.Set("Content-Type", "application/rss+xml; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300, s-maxage=300")
	h.Set("Vary", "Cookie")
	h.Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(body)
}

func xmlEscape(s string) string { return html.EscapeString(s) }

func cdata(s string) string {
	return "<![CDATA[" + strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>") + "]]>"
}

func (a *App) robots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	var b strings.Builder
	// Search engines and AI crawlers are explicitly allowed; only private or
	// duplicate/thin areas are kept out of the index.
	for _, agent := range []string{
		"Googlebot", "Bingbot", "Baiduspider", "DuckDuckBot", "Applebot",
		"Google-Extended", "OAI-SearchBot", "ChatGPT-User", "GPTBot",
		"Claude-SearchBot", "Claude-User", "ClaudeBot", "PerplexityBot", "CCBot",
		"*",
	} {
		b.WriteString("User-agent: " + agent + "\n")
	}
	b.WriteString("Allow: /\n")
	for _, path := range []string{
		"/admin", "/admin/", "/me/", "/api/", "/search", "/*/search",
		"/login", "/register", "/logout", "/forgot", "/reset", "/setup",
		"/subscribe", "/unsubscribe", "/verify",
	} {
		b.WriteString("Disallow: " + path + "\n")
	}
	b.WriteString("LLMs-Txt: " + a.cfg.BaseURL + "/llms.txt\n")
	b.WriteString("Sitemap: " + a.cfg.BaseURL + "/sitemap.xml\n")
	_, _ = w.Write([]byte(b.String()))
}

func (a *App) sitemap(w http.ResponseWriter, r *http.Request) {
	var all []*model.Post
	for offset := 0; ; offset += 100 {
		page, err := a.store.ListPosts(0, "published", 0, offset, 100)
		if err != nil || len(page) == 0 {
			break
		}
		all = append(all, page...)
		if len(page) < 100 {
			break
		}
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:image="http://www.google.com/schemas/sitemap-image/1.1">` + "\n")
	writeURL := func(loc, lastmod, image string) {
		b.WriteString("<url><loc>" + xmlEscape(loc) + "</loc>")
		if t := parseTS(lastmod); !t.IsZero() {
			b.WriteString("<lastmod>" + t.UTC().Format(time.RFC3339) + "</lastmod>")
		}
		if image != "" {
			b.WriteString("<image:image><image:loc>" + xmlEscape(image) + "</image:loc></image:image>")
		}
		b.WriteString("</url>\n")
	}
	latest := ""
	for _, p := range all {
		if t := parseTS(p.UpdatedAt); !t.IsZero() {
			if cur := parseTS(latest); cur.IsZero() || t.After(cur) {
				latest = p.UpdatedAt
			}
		}
	}
	writeURL(a.abs("/"), latest, "")
	writeURL(a.abs("/archive"), latest, "")
	blogs, _ := a.store.ListBlogs()
	for _, blog := range blogs {
		writeURL(a.abs("/"+blog.Username+"/"), blog.UpdatedAt, "")
	}
	for _, p := range all {
		writeURL(a.abs(p.Path()), p.UpdatedAt, firstImageURL(p.ContentHTML, a.cfg.BaseURL))
	}
	if tags, err := a.store.ListTags(200); err == nil {
		for _, tag := range tags {
			if slug, _ := tag["slug"].(string); slug != "" {
				writeURL(a.abs("/tags/"+slug), "", "")
			}
		}
	}
	b.WriteString("</urlset>\n")
	body := []byte(b.String())
	etag := contentETag(body)
	h := w.Header()
	h.Set("Content-Type", "application/xml; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300, s-maxage=300")
	h.Set("Vary", "Cookie")
	h.Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(body)
}
