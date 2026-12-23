package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"blogfreely/internal/i18n"
	"blogfreely/internal/model"
)

// ---------- structured data (schema.org JSON-LD) ----------

func jsonLD(v any) template.JS {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return template.JS(data)
}

func (a *App) contentLang(b *model.Blog) string {
	if b != nil && b.Language != "" {
		return i18n.Normalize(b.Language)
	}
	return a.defaultLang()
}

// absoluteAssetURL makes a site logo URL absolute for feeds and schema.org.
func (a *App) absoluteAssetURL(v string) string {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return ""
	case strings.HasPrefix(v, "http://"), strings.HasPrefix(v, "https://"):
		return v
	case strings.HasPrefix(v, "/"):
		return a.cfg.BaseURL + v
	}
	return ""
}

func (a *App) publisherNode() map[string]any {
	p := map[string]any{
		"@type": "Organization",
		"@id":   a.abs("/") + "#organization",
		"name":  a.siteName(),
		"url":   a.abs("/"),
	}
	if logo := a.absoluteAssetURL(a.siteLogo()); logo != "" {
		p["logo"] = map[string]any{"@type": "ImageObject", "url": logo}
	}
	return p
}

func (a *App) siteStructuredData() template.JS {
	website := map[string]any{
		"@type":       "WebSite",
		"@id":         a.abs("/") + "#website",
		"name":        a.siteName(),
		"url":         a.abs("/"),
		"description": a.siteDescription(),
		"inLanguage":  a.defaultLang(),
		"publisher":   a.publisherNode(),
		"potentialAction": map[string]any{
			"@type": "SearchAction",
			"target": map[string]any{
				"@type":       "EntryPoint",
				"urlTemplate": a.abs("/search") + "?q={search_term_string}",
			},
			"query-input": "required name=search_term_string",
		},
	}
	return jsonLD(map[string]any{"@context": "https://schema.org", "@graph": []any{website}})
}

func (a *App) blogStructuredData(b *model.Blog, posts []*model.Post) template.JS {
	blogURL := a.abs("/" + b.Username + "/")
	graph := []any{map[string]any{
		"@type":       "Blog",
		"@id":         blogURL + "#blog",
		"name":        b.Name(),
		"description": b.Description,
		"url":         blogURL,
		"inLanguage":  a.contentLang(b),
		"publisher":   a.publisherNode(),
	}}
	if len(posts) > 0 {
		items := make([]any, 0, len(posts))
		for i, p := range posts {
			items = append(items, map[string]any{
				"@type":    "ListItem",
				"position": i + 1,
				"url":      a.abs(p.Path()),
				"name":     p.Title,
			})
		}
		graph = append(graph, map[string]any{
			"@type":           "ItemList",
			"@id":             blogURL + "#posts",
			"itemListOrder":   "https://schema.org/ItemListOrderDescending",
			"numberOfItems":   len(items),
			"itemListElement": items,
		})
	}
	return jsonLD(map[string]any{"@context": "https://schema.org", "@graph": graph})
}

// postStructuredData builds schema.org BlogPosting and BreadcrumbList JSON-LD.
// encoding/json escapes HTML characters, so it is safe inside a script element
// guarded by the page's CSP hash.
func (a *App) postStructuredData(b *model.Blog, p *model.Post, image string) template.JS {
	pageURL := a.abs(p.Path())
	blogURL := a.abs("/" + b.Username + "/")
	author := b.Name()
	if author == "" {
		author = p.AuthorName
	}
	desc := p.Summary
	if desc == "" {
		desc = excerptRunes(p.ContentText, 160)
	}
	modified := p.UpdatedAt
	if modified == "" {
		modified = p.PublishedAt
	}
	article := map[string]any{
		"@context":         "https://schema.org",
		"@type":            "BlogPosting",
		"@id":              pageURL + "#article",
		"headline":         p.Title,
		"description":      desc,
		"datePublished":    p.PublishedAt,
		"dateModified":     modified,
		"mainEntityOfPage": map[string]any{"@type": "WebPage", "@id": pageURL},
		"url":              pageURL,
		"author":           map[string]any{"@type": "Person", "name": author, "url": blogURL},
		"publisher":        a.publisherNode(),
		"isPartOf": map[string]any{
			"@type": "Blog", "@id": blogURL + "#blog", "name": b.Name(), "url": blogURL,
		},
		"inLanguage": a.contentLang(b),
	}
	if b.Name() != "" {
		article["articleSection"] = b.Name()
	}
	if image != "" {
		article["image"] = image
	}
	if len(p.Tags) > 0 {
		article["keywords"] = strings.Join(p.Tags, ", ")
	}
	if wc := utf8.RuneCountInString(strings.TrimSpace(p.ContentText)); wc > 0 {
		article["wordCount"] = wc
	}
	breadcrumb := map[string]any{
		"@type": "BreadcrumbList",
		"@id":   pageURL + "#breadcrumb",
		"itemListElement": []any{
			map[string]any{"@type": "ListItem", "position": 1, "name": a.siteName(), "item": a.abs("/")},
			map[string]any{"@type": "ListItem", "position": 2, "name": b.Name(), "item": blogURL},
			map[string]any{"@type": "ListItem", "position": 3, "name": p.Title, "item": pageURL},
		},
	}
	return jsonLD(map[string]any{"@context": "https://schema.org", "@graph": []any{article, breadcrumb}})
}

// ---------- llms.txt ----------

func (a *App) llmsTxt(w http.ResponseWriter, r *http.Request) {
	posts, err := a.store.ListPosts(0, "published", 0, 0, 50)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	blogs, _ := a.store.ListBlogs()

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", a.siteName())
	if desc := strings.TrimSpace(a.siteDescription()); desc != "" {
		fmt.Fprintf(&b, "> %s\n\n", desc)
	}
	fmt.Fprintf(&b, "站点：%s\n\n", a.cfg.BaseURL)

	if len(blogs) > 0 {
		b.WriteString("## 博客\n\n")
		for _, bl := range blogs {
			fmt.Fprintf(&b, "- [%s](%s)", bl.Name(), a.abs("/"+bl.Username+"/"))
			if desc := strings.TrimSpace(bl.Description); desc != "" {
				fmt.Fprintf(&b, "：%s", desc)
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	if len(posts) > 0 {
		b.WriteString("## 近期文章\n\n")
		for _, p := range posts {
			fmt.Fprintf(&b, "- [%s](%s)", p.Title, a.abs(p.Path()))
			summary := strings.Join(strings.Fields(p.Summary), " ")
			if summary == "" {
				summary = strings.Join(strings.Fields(excerptRunes(p.ContentText, 120)), " ")
			}
			if summary != "" {
				fmt.Fprintf(&b, "：%s", summary)
			}
			var meta []string
			if t := parseTS(p.PublishedAt); !t.IsZero() {
				meta = append(meta, t.UTC().Format("2006-01-02"))
			}
			if p.BlogTitle != "" {
				meta = append(meta, p.BlogTitle)
			}
			if len(meta) > 0 {
				fmt.Fprintf(&b, "（%s）", strings.Join(meta, "，"))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	b.WriteString("## 订阅与接口\n\n")
	fmt.Fprintf(&b, "- [全站 RSS](%s)\n", a.abs("/feed.xml"))
	for _, bl := range blogs {
		fmt.Fprintf(&b, "- [%s RSS](%s)\n", bl.Name(), a.abs("/"+bl.Username+"/feed.xml"))
	}
	fmt.Fprintf(&b, "- [站点地图](%s)\n", a.abs("/sitemap.xml"))
	fmt.Fprintf(&b, "- [首页](%s)\n", a.abs("/"))

	body := []byte(b.String())
	etag := contentETag(body)
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300, s-maxage=300")
	h.Set("Vary", "Cookie")
	h.Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(body)
}

// ---------- IndexNow ----------

func validIndexNowKey(key string) bool {
	if len(key) < 8 || len(key) > 128 {
		return false
	}
	for _, r := range key {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return true
}

// ensureIndexNowKey returns the persisted IndexNow key, creating one on first
// run. Search engines fetch /<key>.txt to verify submissions.
func (a *App) ensureIndexNowKey() string {
	if key := a.store.Setting("indexnow_key", ""); validIndexNowKey(key) {
		return key
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	key := hex.EncodeToString(buf)
	if err := a.store.SetSetting("indexnow_key", key); err != nil {
		return ""
	}
	return key
}

func (a *App) indexNowKeyFile(w http.ResponseWriter, r *http.Request) {
	key := a.store.Setting("indexnow_key", "")
	if !validIndexNowKey(key) || r.URL.Path != "/"+key+".txt" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = io.WriteString(w, key)
}

// indexNowPing notifies IndexNow (Bing, Yandex and other participants) that
// the given public URLs were added, updated or removed. It is best-effort and
// never runs against non-public or plain-http hosts (local deployments and
// tests), where IndexNow cannot verify the key file.
func (a *App) indexNowPing(urls ...string) {
	u, err := url.Parse(a.cfg.BaseURL)
	if err != nil || u.Scheme != "https" {
		return
	}
	host := u.Hostname()
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".test") || strings.HasSuffix(host, ".invalid") ||
		strings.HasSuffix(host, ".example") {
		return
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return
	}
	key := a.store.Setting("indexnow_key", "")
	if !validIndexNowKey(key) {
		return
	}
	seen := map[string]bool{}
	urls2 := make([]string, 0, len(urls))
	for _, raw := range urls {
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		urls2 = append(urls2, raw)
	}
	if len(urls2) == 0 {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"host":        host,
		"key":         key,
		"keyLocation": a.abs("/" + key + ".txt"),
		"urlList":     urls2,
	})
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			"https://api.indexnow.org/indexnow", bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := a.client.Do(req)
		if err != nil {
			a.log.Warn("indexnow ping", "err", err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
			a.log.Warn("indexnow status", "status", resp.StatusCode)
		}
	}()
}
