package app

import (
	"fmt"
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
	a.writeFeed(w, r, a.siteName(), a.siteDescription(), a.abs("/feed.xml"), a.abs("/"), posts)
}

func (a *App) blogFeed(w http.ResponseWriter, r *http.Request) {
	blog, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	posts, _ := a.store.ListPosts(blog.ID, "published", 0, 0, 30)
	a.writeFeed(w, r, blog.Title, blog.Description, a.abs("/"+blog.Alias+"/feed/"),
		a.abs("/"+blog.Alias+"/"), posts)
}

func (a *App) writeFeed(w http.ResponseWriter, r *http.Request, title, desc, self, link string, posts []*model.Post) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom" xmlns:content="http://purl.org/rss/1.0/modules/content/">` + "\n")
	b.WriteString("<channel>\n")
	b.WriteString("<title>" + xmlEscape(title) + "</title>\n")
	b.WriteString("<link>" + xmlEscape(link) + "</link>\n")
	b.WriteString("<description>" + xmlEscape(desc) + "</description>\n")
	b.WriteString(`<atom:link href="` + xmlEscape(self) + `" rel="self" type="application/rss+xml"/>` + "\n")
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
		url := a.abs("/" + p.BlogAlias + "/" + p.Slug)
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
	fmt.Fprintf(w, "User-agent: *\nAllow: /\nSitemap: %s/sitemap.xml\n", a.cfg.BaseURL)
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
	b.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	writeURL := func(loc, lastmod string) {
		b.WriteString("<url><loc>" + xmlEscape(loc) + "</loc>")
		if t := parseTS(lastmod); !t.IsZero() {
			b.WriteString("<lastmod>" + t.Format("2006-01-02") + "</lastmod>")
		}
		b.WriteString("</url>\n")
	}
	writeURL(a.abs("/"), "")
	writeURL(a.abs("/archive"), "")
	blogs, _ := a.store.ListBlogs()
	for _, blog := range blogs {
		writeURL(a.abs("/"+blog.Alias+"/"), blog.UpdatedAt)
	}
	for _, p := range all {
		writeURL(a.abs("/"+p.BlogAlias+"/"+p.Slug), p.UpdatedAt)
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
