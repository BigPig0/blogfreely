package app

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"blogfreely/internal/model"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return false
	}
	return true
}

func apiPostView(p *model.Post) map[string]any {
	url := p.Path()
	return map[string]any{
		"id": p.ID, "blog_id": p.BlogID, "blog": p.BlogAlias,
		"slug": p.Slug, "title": p.Title, "summary": p.Summary,
		"body": p.ContentMD, "html": p.ContentHTML, "status": p.Status,
		"tags": p.Tags, "pinned": p.Pinned, "url": url,
		"published_at": p.PublishedAt, "created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
		"comments": p.Comments,
	}
}

func (a *App) apiMe(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	profile := map[string]any{"id": u.ID, "alias": u.Username, "title": u.Name(),
		"description": u.Description, "url": "/" + u.Username + "/"}
	writeJSON(w, 200, map[string]any{
		"id": u.ID, "username": u.Username, "email": u.Email, "name": u.Name(),
		"role": u.Role, "language": u.Language, "description": u.Description,
		"blogs": []map[string]any{profile},
	})
}

func (a *App) apiPosts(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	status := r.URL.Query().Get("status")
	authorID := int64(0)
	if !u.IsAdmin() {
		authorID = u.ID
	}
	page := pageParam(r)
	posts, err := a.store.ListPosts(0, status, authorID, (page-1)*20, 20)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	out := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		out = append(out, apiPostView(p))
	}
	total, _ := a.store.CountPosts(0, status, authorID)
	writeJSON(w, 200, map[string]any{"posts": out, "total": total, "page": page})
}

func (a *App) apiPost(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	if !a.canEditPost(u, p) && p.Status != "published" {
		writeJSON(w, 403, map[string]string{"error": "forbidden"})
		return
	}
	writeJSON(w, 200, apiPostView(p))
}

func (a *App) apiPostCreate(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	if !a.apiWriteAllowed(w, u) {
		return
	}
	var in struct {
		BlogID    int64    `json:"blog_id"`
		Blog      string   `json:"blog"`
		Title     string   `json:"title"`
		Slug      string   `json:"slug"`
		Summary   string   `json:"summary"`
		Body      string   `json:"body"`
		ContentMD string   `json:"content_md"`
		Status    string   `json:"status"`
		Tags      []string `json:"tags"`
		Pinned    bool     `json:"pinned"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	// Every account is its own profile/blog; a caller may repeat its own
	// username/id for compatibility, but cannot publish as another profile.
	if (in.BlogID > 0 && in.BlogID != u.ID) ||
		(in.Blog != "" && !strings.EqualFold(in.Blog, u.Username)) {
		writeJSON(w, 403, map[string]string{"error": "forbidden: you can only publish to your own profile"})
		return
	}
	blog := u
	title := strings.TrimSpace(in.Title)
	if title == "" {
		writeJSON(w, 400, map[string]string{"error": "title is required"})
		return
	}
	if a.postQuotaReached(u) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "daily post limit reached"})
		return
	}
	status := in.Status
	if status != "published" {
		status = "draft"
	}
	content := in.ContentMD
	if content == "" {
		content = in.Body
	}
	slug := strings.TrimSpace(in.Slug)
	if slug == "" {
		slug = slugify(title)
	}
	if !validPostSlug(slug) {
		writeJSON(w, 400, map[string]string{"error": "slug may only contain lowercase letters, numbers and hyphens"})
		return
	}
	slug = a.uniqueSlug(u.ID, slug, 0)
	html, text := a.md.Render(content)
	p := &model.Post{BlogID: u.ID, AuthorID: u.ID, Slug: slug, Title: title,
		Summary: strings.TrimSpace(in.Summary), ContentMD: content, ContentHTML: html,
		ContentText: text, Status: status, Pinned: in.Pinned}
	if status == "published" {
		p.PublishedAt = time.Now().UTC().Format(time.RFC3339)
	}
	id, err := a.store.CreatePost(p)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not create post"})
		return
	}
	p.ID = id
	p.BlogAlias = u.Username
	p.BlogTitle = u.Name()
	p.AuthorName = u.Name()
	_ = a.store.SetPostTags(id, in.Tags)
	a.invalidateBlogPages(r, u.Username)
	if status == "published" {
		a.onPostPublished(r, p, blog, true)
	}
	writeJSON(w, 201, apiPostView(p))
}

func (a *App) apiPostUpdate(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	if !a.apiWriteAllowed(w, u) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	if !a.canEditPost(u, p) {
		writeJSON(w, 403, map[string]string{"error": "forbidden"})
		return
	}
	var in struct {
		Title     *string   `json:"title"`
		Slug      *string   `json:"slug"`
		Summary   *string   `json:"summary"`
		Body      *string   `json:"body"`
		ContentMD *string   `json:"content_md"`
		Status    *string   `json:"status"`
		Tags      *[]string `json:"tags"`
		Pinned    *bool     `json:"pinned"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	wasPublished := p.Status == "published"
	oldPath := p.Path()
	if in.Title != nil {
		p.Title = strings.TrimSpace(*in.Title)
	}
	if in.Slug != nil && strings.TrimSpace(*in.Slug) != "" {
		slug := strings.TrimSpace(*in.Slug)
		if slug != p.Slug && !validPostSlug(slug) {
			writeJSON(w, 400, map[string]string{"error": "slug may only contain lowercase letters, numbers and hyphens"})
			return
		}
		p.Slug = a.uniqueSlug(p.AuthorID, slug, p.ID)
	}
	if in.Summary != nil {
		p.Summary = *in.Summary
	}
	if in.ContentMD != nil {
		p.ContentMD = *in.ContentMD
	}
	if in.Body != nil {
		p.ContentMD = *in.Body
	}
	if in.Status != nil {
		if *in.Status == "published" {
			p.Status = "published"
		} else {
			p.Status = "draft"
		}
	}
	if in.Pinned != nil {
		p.Pinned = *in.Pinned
	}
	p.ContentHTML, p.ContentText = a.md.Render(p.ContentMD)
	if p.Status == "published" && p.PublishedAt == "" {
		p.PublishedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := a.store.UpdatePost(p); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not update post"})
		return
	}
	if in.Tags != nil {
		_ = a.store.SetPostTags(p.ID, *in.Tags)
	}
	blog, _ := a.store.BlogByID(p.AuthorID)
	if blog != nil {
		p.BlogAlias = blog.Username
		p.BlogTitle = blog.Name()
		a.invalidateBlogPages(r, blog.Username)
	}
	if p.Status == "published" {
		a.onPostPublished(r, p, blog, !wasPublished)
	}
	if wasPublished && (p.Status != "published" || p.Path() != oldPath) {
		a.indexNowPing(a.abs(oldPath))
	}
	writeJSON(w, 200, apiPostView(p))
}

func (a *App) apiPostDelete(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	if !a.apiWriteAllowed(w, u) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	if !a.canEditPost(u, p) {
		writeJSON(w, 403, map[string]string{"error": "forbidden"})
		return
	}
	if p.APID != "" {
		if blog, err := a.store.BlogByID(p.AuthorID); err == nil {
			a.federateDelete(p, blog)
		}
	}
	_ = a.store.DeletePost(id)
	a.invalidateBlogPages(r, p.BlogAlias)
	a.indexNowPing(a.abs(p.Path()))
	writeJSON(w, 200, map[string]any{"deleted": true})
}

// ---------- WriteFreely-compatible collections API ----------

func wantsActivityJSON(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "application/activity+json") ||
		strings.Contains(accept, "application/ld+json")
}

func (a *App) apiCollection(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("alias")
	if wantsActivityJSON(r) {
		r.SetPathValue("blog", alias)
		a.actor(w, r)
		return
	}
	b, err := a.store.BlogByAlias(alias)
	if err != nil {
		writeJSON(w, 404, map[string]any{"code": 404, "error_msg": "collection not found"})
		return
	}
	writeJSON(w, 200, map[string]any{"code": 200, "data": map[string]any{
		"id": b.ID, "alias": b.Username, "title": b.Name(), "description": b.Description,
		"url": "/" + b.Username + "/",
	}})
}

func (a *App) apiCollectionPosts(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("alias"))
	if err != nil {
		writeJSON(w, 404, map[string]any{"code": 404, "error_msg": "collection not found"})
		return
	}
	posts, _ := a.store.ListPosts(b.ID, "published", 0, 0, 100)
	out := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		out = append(out, map[string]any{
			"id": p.ID, "slug": p.Slug, "title": p.Title, "body": p.ContentMD,
			"html": p.ContentHTML, "created": p.PublishedAt, "updated": p.UpdatedAt,
		})
	}
	writeJSON(w, 200, map[string]any{"code": 200, "data": map[string]any{"posts": out}})
}

func (a *App) apiCollectionPostCreate(w http.ResponseWriter, r *http.Request) {
	u := a.apiUser(r)
	if u == nil {
		writeJSON(w, 401, map[string]any{"code": 401, "error_msg": "authentication required"})
		return
	}
	if !a.limits.Allow("api-write:"+strconv.FormatInt(u.ID, 10), 60, time.Minute) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"code": 429, "error_msg": "rate limit exceeded"})
		return
	}
	b, err := a.store.BlogByAlias(r.PathValue("alias"))
	if err != nil || b.ID != u.ID {
		writeJSON(w, 403, map[string]any{"code": 403, "error_msg": "forbidden: you can only publish to your own profile"})
		return
	}
	var in struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Slug    string `json:"slug"`
		Created string `json:"created"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Title) == "" {
		writeJSON(w, 400, map[string]any{"code": 400, "error_msg": "title is required"})
		return
	}
	if a.postQuotaReached(u) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"code": 429, "error_msg": "daily post limit reached"})
		return
	}
	slug := strings.TrimSpace(in.Slug)
	if slug == "" {
		slug = slugify(in.Title)
	}
	if !validPostSlug(slug) {
		writeJSON(w, 400, map[string]any{"code": 400, "error_msg": "slug may only contain lowercase letters, numbers and hyphens"})
		return
	}
	slug = a.uniqueSlug(b.ID, slug, 0)
	html, text := a.md.Render(in.Body)
	p := &model.Post{BlogID: b.ID, AuthorID: u.ID, Slug: slug, Title: in.Title,
		ContentMD: in.Body, ContentHTML: html, ContentText: text, Status: "published",
		PublishedAt: time.Now().UTC().Format(time.RFC3339)}
	if in.Created != "" {
		if t, err := time.Parse(time.RFC3339, in.Created); err == nil {
			p.PublishedAt = t.UTC().Format(time.RFC3339)
		}
	}
	id, err := a.store.CreatePost(p)
	if err != nil {
		writeJSON(w, 500, map[string]any{"code": 500, "error_msg": "could not create post"})
		return
	}
	p.ID = id
	p.BlogAlias = b.Username
	p.BlogTitle = b.Name()
	p.AuthorName = b.Name()
	a.invalidateBlogPages(r, b.Username)
	a.onPostPublished(r, p, b, true)
	writeJSON(w, 201, map[string]any{"code": 201, "data": map[string]any{
		"id": id, "slug": slug, "title": p.Title, "body": p.ContentMD,
		"url": p.Path(), "created": p.PublishedAt,
	}})
}

var _ = errors.Is
var _ = io.EOF

// apiWriteAllowed rate limits mutating API requests per account.
func (a *App) apiWriteAllowed(w http.ResponseWriter, u *model.User) bool {
	if a.limits.Allow("api-write:"+strconv.FormatInt(u.ID, 10), 60, time.Minute) {
		return true
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
	return false
}
