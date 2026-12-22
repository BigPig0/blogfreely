package app

import (
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"blogfreely/internal/db"
	"blogfreely/internal/federation"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

var themeNames = []string{"default", "paper", "dark", "mono", "painkiller"}

func (a *App) adminDashboard(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	stats := map[string]int{}
	stats["posts"], _ = a.store.CountPosts(0, "published", 0)
	stats["comments"], _ = a.store.CountComments("")
	stats["pending"], _ = a.store.CountComments("pending")
	stats["users"], _ = a.store.CountUsers()
	stats["subscribers"], _ = a.store.CountSubscribers("confirmed")
	a.render(w, r, 200, "admin_dashboard", &Page{
		Title: a.i18n.T(currentLang(r), "admin.dashboard"),
		User:  u,
		Stats: stats,
	})
}

func (a *App) meHome(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/me/posts", http.StatusFound)
}

func (a *App) blogsFor(u *model.User) []*model.Blog {
	if u.IsAdmin() {
		all, _ := a.store.ListBlogs()
		return all
	}
	all, _ := a.store.BlogsByOwner(u.ID)
	return all
}

// blogsForArea returns every blog in the site admin area and only the
// member's own blogs in the writing area.
func (a *App) blogsForArea(u *model.User, adminArea bool) []*model.Blog {
	if adminArea && u.IsAdmin() {
		all, _ := a.store.ListBlogs()
		return all
	}
	all, _ := a.store.BlogsByOwner(u.ID)
	return all
}

func (a *App) canManageBlog(u *model.User, b *model.Blog) bool {
	return u != nil && b != nil && (u.IsAdmin() || b.OwnerID == u.ID)
}

func (a *App) canManageBlogArea(u *model.User, b *model.Blog, adminArea bool) bool {
	if adminArea {
		return a.canManageBlog(u, b)
	}
	return u != nil && b != nil && b.OwnerID == u.ID
}

func (a *App) canEditPost(u *model.User, p *model.Post) bool {
	if u == nil || p == nil {
		return false
	}
	if u.IsAdmin() || p.AuthorID == u.ID {
		return true
	}
	b, err := a.store.BlogByID(p.BlogID)
	return err == nil && b.OwnerID == u.ID
}

func (a *App) canEditPostArea(u *model.User, p *model.Post, adminArea bool) bool {
	if adminArea {
		return a.canEditPost(u, p)
	}
	if u == nil || p == nil {
		return false
	}
	if p.AuthorID == u.ID {
		return true
	}
	b, err := a.store.BlogByID(p.BlogID)
	return err == nil && b.OwnerID == u.ID
}

func (a *App) adminPosts(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	page := pageParam(r)
	status := r.URL.Query().Get("status")
	if status != "draft" && status != "published" {
		status = ""
	}
	authorID := int64(0)
	if !adminArea {
		authorID = u.ID
	}
	const per = 30
	posts, err := a.store.ListPosts(0, status, authorID, (page-1)*per, per)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	total, _ := a.store.CountPosts(0, status, authorID)
	a.render(w, r, 200, "admin_posts", &Page{
		Title:      a.i18n.T(currentLang(r), "admin.posts"),
		User:       u,
		Posts:      posts,
		Pagination: paginate(r, total, per, page),
		Query:      status,
	})
}

func (a *App) adminPostNew(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	blogs := a.blogsForArea(u, adminArea)
	if len(blogs) == 0 {
		if _, err := a.createBlogForUser(u, u.Username, "", currentLang(r)); err != nil {
			a.renderError(w, r, 500, "error.server")
			return
		}
		blogs = a.blogsForArea(u, adminArea)
	}
	selected := int64(0)
	if len(blogs) > 0 {
		selected = blogs[0].ID
	}
	if v := r.URL.Query().Get("blog"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			for _, b := range blogs {
				if b.ID == n {
					selected = n
				}
			}
		}
	}
	a.render(w, r, 200, "admin_editor", &Page{
		Title:        a.i18n.T(currentLang(r), "admin.new_post"),
		User:         u,
		Blogs:        blogs,
		Blog:         blogByID(blogs, selected),
		Form:         map[string]string{"status": "draft", "blog_id": strconv.FormatInt(selected, 10)},
		Message:      "new",
		EditorAssets: true,
	})
}

func blogByID(blogs []*model.Blog, id int64) *model.Blog {
	for _, b := range blogs {
		if b.ID == id {
			return b
		}
	}
	if len(blogs) > 0 {
		return blogs[0]
	}
	return nil
}

func splitTags(s string) []string {
	s = strings.ReplaceAll(s, "，", ",")
	s = strings.ReplaceAll(s, ";", ",")
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func postForm(r *http.Request) (title, slug, summary, content, status, tags string, pinned bool, blogID int64) {
	title = strings.TrimSpace(r.FormValue("title"))
	slug = strings.TrimSpace(r.FormValue("slug"))
	summary = strings.TrimSpace(r.FormValue("summary"))
	content = r.FormValue("content_md")
	status = r.FormValue("status")
	if status != "published" {
		status = "draft"
	}
	tags = r.FormValue("tags")
	pinned = r.FormValue("pinned") == "1"
	blogID, _ = strconv.ParseInt(r.FormValue("blog_id"), 10, 64)
	return
}

// scheduleAt reads the datetime-local field as UTC. An empty value means the
// post is saved in the selected status right away.
func scheduleAt(r *http.Request) (string, bool) {
	raw := strings.TrimSpace(r.FormValue("scheduled_at"))
	if raw == "" {
		return "", true
	}
	t, err := time.ParseInLocation("2006-01-02T15:04", raw, time.UTC)
	if err != nil {
		return "", false
	}
	if !t.After(time.Now().UTC()) {
		return "", false
	}
	return t.UTC().Format(time.RFC3339), true
}

// scheduleInput formats a stored RFC3339 time for a datetime-local input.
func scheduleInput(ts string) string {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04")
}

// applyFormSchedule keeps a post as a draft until its scheduled time.
func applyFormSchedule(p *model.Post, scheduled string) {
	p.ScheduledAt = scheduled
	if scheduled != "" {
		p.Status = "draft"
		p.PublishedAt = ""
	}
}

func (a *App) uniqueSlug(blogID int64, base string, excludeID int64) string {
	base = strings.Trim(base, "-")
	if base == "" {
		base = "post-" + strconv.FormatInt(time.Now().Unix(), 36)
	}
	for i := 0; i < 100; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d", base, i+1)
		}
		if !a.store.SlugExists(blogID, candidate, excludeID) {
			return candidate
		}
	}
	return fmt.Sprintf("%s-%d", base, time.Now().UnixNano())
}

func (a *App) adminPostCreate(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	title, slug, summary, content, status, tags, pinned, blogID := postForm(r)
	blog, err := a.store.BlogByID(blogID)
	if err != nil || !a.canManageBlogArea(u, blog, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	lang := currentLang(r)
	form := map[string]string{"title": title, "slug": slug, "summary": summary, "content_md": content,
		"status": status, "tags": tags, "blog_id": strconv.FormatInt(blogID, 10),
		"scheduled_at": strings.TrimSpace(r.FormValue("scheduled_at"))}
	if title == "" {
		a.render(w, r, 400, "admin_editor", &Page{Title: a.i18n.T(lang, "admin.new_post"), User: u,
			Blogs: a.blogsForArea(u, adminArea), Blog: blog, Form: form, Message: "new",
			Errors: []string{a.i18n.T(lang, "error.required")}})
		return
	}
	if a.postQuotaReached(u) {
		a.render(w, r, http.StatusTooManyRequests, "admin_editor", &Page{
			Title: a.i18n.T(lang, "admin.new_post"), User: u, Message: "new",
			Blogs: a.blogsForArea(u, adminArea), Blog: blog, Form: form,
			Errors: []string{a.i18n.T(lang, "error.post_daily_limit")}})
		return
	}
	scheduled, ok := scheduleAt(r)
	if !ok {
		a.render(w, r, 400, "admin_editor", &Page{Title: a.i18n.T(lang, "admin.new_post"), User: u,
			Blogs: a.blogsForArea(u, adminArea), Blog: blog, Form: form, Message: "new",
			Errors: []string{a.i18n.T(lang, "error.schedule_time")}})
		return
	}
	if slug == "" {
		slug = slugify(title)
	}
	if !validPostSlug(slug) {
		a.render(w, r, 400, "admin_editor", &Page{Title: a.i18n.T(lang, "admin.new_post"), User: u,
			Blogs: a.blogsForArea(u, adminArea), Blog: blog, Form: form, Message: "new",
			Errors: []string{a.i18n.T(lang, "error.slug_invalid")}})
		return
	}
	slug = a.uniqueSlug(blog.ID, slug, 0)
	html, text := a.md.Render(content)
	p := &model.Post{
		BlogID: blog.ID, AuthorID: u.ID, Slug: slug, Title: title, Summary: summary,
		ContentMD: content, ContentHTML: html, ContentText: text, Status: status, Pinned: pinned,
	}
	applyFormSchedule(p, scheduled)
	if p.Status == "published" {
		p.PublishedAt = time.Now().UTC().Format(time.RFC3339)
	}
	id, err := a.store.CreatePost(p)
	if err != nil {
		a.log.Error("create post", "err", err)
		a.renderError(w, r, 500, "error.server")
		return
	}
	p.ID = id
	p.BlogAlias = blog.Alias
	p.BlogTitle = blog.Title
	p.AuthorName = blog.Title
	_ = a.store.SetPostTags(id, splitTags(tags))
	a.invalidateBlogPages(r, blog.Alias)
	if p.Status == "published" {
		a.onPostPublished(r, p, blog, true)
	}
	areaRedirect(w, r, "/posts?ok=admin.saved")
}

func (a *App) adminPostEdit(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !a.canEditPostArea(u, p, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	tags, _ := a.store.TagsForPost(p.ID)
	blogs := a.blogsForArea(u, adminArea)
	a.render(w, r, 200, "admin_editor", &Page{
		Title:        a.i18n.T(currentLang(r), "admin.edit_post"),
		User:         u,
		Post:         p,
		Blog:         blogByID(blogs, p.BlogID),
		Blogs:        blogs,
		EditorAssets: true,
		Form: map[string]string{
			"title": p.Title, "slug": p.Slug, "summary": p.Summary, "content_md": p.ContentMD,
			"status": p.Status, "tags": strings.Join(tags, ", "), "blog_id": strconv.FormatInt(p.BlogID, 10),
			"pinned": boolString(p.Pinned), "scheduled_at": scheduleInput(p.ScheduledAt),
		},
	})
}

func (a *App) adminPostUpdate(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !a.canEditPostArea(u, p, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	title, slug, summary, content, status, tags, pinned, blogID := postForm(r)
	blog, err := a.store.BlogByID(blogID)
	if err != nil || !a.canManageBlogArea(u, blog, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	lang := currentLang(r)
	if title == "" {
		a.render(w, r, 400, "admin_editor", &Page{Title: a.i18n.T(lang, "admin.edit_post"), User: u,
			Post: p, Blog: blog, Blogs: a.blogsForArea(u, adminArea),
			Form:   map[string]string{"title": title, "content_md": content, "scheduled_at": strings.TrimSpace(r.FormValue("scheduled_at"))},
			Errors: []string{a.i18n.T(lang, "error.required")}})
		return
	}
	scheduled, ok := scheduleAt(r)
	if !ok {
		a.render(w, r, 400, "admin_editor", &Page{Title: a.i18n.T(lang, "admin.edit_post"), User: u,
			Post: p, Blog: blog, Blogs: a.blogsForArea(u, adminArea),
			Form:   map[string]string{"title": title, "content_md": content, "scheduled_at": strings.TrimSpace(r.FormValue("scheduled_at"))},
			Errors: []string{a.i18n.T(lang, "error.schedule_time")}})
		return
	}
	previous := *p
	if slug == "" {
		slug = slugify(title)
	}
	if slug != p.Slug && !validPostSlug(slug) {
		a.render(w, r, 400, "admin_editor", &Page{Title: a.i18n.T(lang, "admin.edit_post"), User: u,
			Post: p, Blog: blog, Blogs: a.blogsForArea(u, adminArea),
			Form: map[string]string{
				"title": title, "slug": slug, "summary": summary, "content_md": content,
				"status": status, "tags": tags, "blog_id": strconv.FormatInt(blogID, 10),
				"pinned": boolString(pinned), "scheduled_at": strings.TrimSpace(r.FormValue("scheduled_at")),
			},
			Errors: []string{a.i18n.T(lang, "error.slug_invalid")}})
		return
	}
	slug = a.uniqueSlug(blog.ID, slug, p.ID)
	wasPublished := p.Status == "published"
	p.BlogID = blog.ID
	p.Slug = slug
	p.Title = title
	p.Summary = summary
	p.ContentMD = content
	p.ContentHTML, p.ContentText = a.md.Render(content)
	p.Status = status
	p.Pinned = pinned
	applyFormSchedule(p, scheduled)
	if p.Status == "published" && p.PublishedAt == "" {
		p.PublishedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := a.store.UpdatePost(p); err != nil {
		a.log.Error("update post", "err", err)
		a.renderError(w, r, 500, "error.server")
		return
	}
	if previous.Title != p.Title || previous.Summary != p.Summary || previous.ContentMD != p.ContentMD {
		if err := a.store.SaveRevision(&model.PostRevision{
			PostID: p.ID, AuthorID: u.ID, Title: previous.Title, Summary: previous.Summary,
			ContentMD: previous.ContentMD, ContentHTML: previous.ContentHTML,
			ContentText: previous.ContentText,
		}); err != nil {
			a.log.Warn("save post revision", "post", p.ID, "err", err)
		}
	}
	_ = a.store.SetPostTags(p.ID, splitTags(tags))
	p.BlogAlias = blog.Alias
	p.BlogTitle = blog.Title
	p.AuthorName = blog.Title
	if previous.BlogAlias != "" && !strings.EqualFold(previous.BlogAlias, blog.Alias) {
		a.invalidateBlogPages(r, previous.BlogAlias)
	}
	a.invalidateBlogPages(r, blog.Alias)
	if p.Status == "published" {
		a.onPostPublished(r, p, blog, !wasPublished)
	}
	if wasPublished && (p.Status != "published" || p.Path() != previous.Path()) {
		a.indexNowPing(a.abs(previous.Path()))
	}
	areaRedirect(w, r, "/posts?ok=admin.saved")
}

func (a *App) adminPostDelete(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !a.canEditPostArea(u, p, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	if p.APID != "" {
		if blog, err := a.store.BlogByID(p.BlogID); err == nil {
			a.federateDelete(p, blog)
		}
	}
	_ = a.store.DeletePost(id)
	a.invalidateBlogPages(r, p.BlogAlias)
	a.indexNowPing(a.abs(p.Path()))
	areaRedirect(w, r, "/posts?ok=admin.deleted")
}

// ---------- users ----------

func (a *App) adminUsers(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	users, err := a.store.ListUsers()
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	a.render(w, r, 200, "admin_users", &Page{
		Title: a.i18n.T(currentLang(r), "admin.users"),
		User:  u,
		Users: users,
	})
}

// blogPolicyFromForm reads the per-account blog policy fields shared by the
// user create and edit forms. A disabled policy keeps the stored limit so it
// is restored when the administrator re-enables creation.
func blogPolicyFromForm(r *http.Request) (bool, int) {
	canCreate := r.FormValue("can_create_blogs") == "1"
	maxBlogs := 1
	if v, err := strconv.Atoi(strings.TrimSpace(r.FormValue("max_blogs"))); err == nil && v > 0 {
		maxBlogs = v
	}
	if maxBlogs > 100 {
		maxBlogs = 100
	}
	return canCreate, maxBlogs
}

func (a *App) adminUserCreate(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	display := strings.TrimSpace(r.FormValue("display_name"))
	password := r.FormValue("password")
	role := r.FormValue("role")
	if role != "admin" {
		role = "author"
	}
	if !validUsername(username) || !validEmail(email) || len(password) < 8 {
		http.Redirect(w, r, "/admin/users?err=error.bad_request", http.StatusSeeOther)
		return
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		http.Redirect(w, r, "/admin/users?err=error.server", http.StatusSeeOther)
		return
	}
	if display == "" {
		display = username
	}
	canCreate, maxBlogs := blogPolicyFromForm(r)
	newUser := &model.User{Username: username, Email: email, PasswordHash: hash, DisplayName: display,
		Role: role, Status: "active", Language: a.defaultLang(), EmailVerified: true,
		CanCreateBlogs: canCreate, MaxBlogs: maxBlogs, CreatedByAdmin: true}
	id, err := a.store.CreateUser(newUser)
	if err != nil {
		if db.IsUnique(err) {
			http.Redirect(w, r, "/admin/users?err=auth.username_taken", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/users?err=error.server", http.StatusSeeOther)
		return
	}
	newUser.ID = id
	if _, err := a.createBlogForUser(newUser, username, "", a.defaultLang()); err != nil {
		a.log.Warn("create user blog", "err", err)
	}
	http.Redirect(w, r, "/admin/users?ok=admin.saved", http.StatusSeeOther)
}

func (a *App) adminUserUpdate(w http.ResponseWriter, r *http.Request) {
	admin := a.requireAdmin(w, r)
	if admin == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := a.store.UserByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	role := r.FormValue("role")
	status := r.FormValue("status")
	if role != "admin" {
		role = "author"
	}
	if status != "disabled" {
		status = "active"
	}
	if target.ID == admin.ID {
		// Never allow the last admin to lock themselves out.
		role = target.Role
		status = "active"
	}
	if err := a.store.SetUserRoleStatus(id, role, status); err != nil {
		http.Redirect(w, r, "/admin/users?err=error.server", http.StatusSeeOther)
		return
	}
	canCreate, maxBlogs := blogPolicyFromForm(r)
	if err := a.store.SetUserBlogPolicy(id, canCreate, maxBlogs); err != nil {
		http.Redirect(w, r, "/admin/users?err=error.server", http.StatusSeeOther)
		return
	}
	if pw := r.FormValue("password"); pw != "" {
		if len(pw) < 8 {
			http.Redirect(w, r, "/admin/users?err=auth.password_short", http.StatusSeeOther)
			return
		}
		hash, err := security.HashPassword(pw)
		if err == nil {
			_ = a.store.SetPassword(id, hash)
			_ = a.store.DeleteUserSessions(id)
		}
	}
	http.Redirect(w, r, "/admin/users?ok=admin.saved", http.StatusSeeOther)
}

// ---------- blogs ----------

func (a *App) adminBlogs(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	blogs := a.blogsForArea(u, adminArea)
	canCreate := u.IsAdmin() || (u.CanCreateBlogs && len(blogs) < u.MaxBlogs)
	var users []*model.User
	if adminArea && u.IsAdmin() {
		users, _ = a.store.ListUsers()
	}
	a.render(w, r, 200, "admin_blogs", &Page{
		Title:         a.i18n.T(currentLang(r), "admin.blogs"),
		User:          u,
		Blogs:         blogs,
		Users:         users,
		CanCreateBlog: canCreate,
	})
}

func (a *App) adminBlogCreate(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	ownerID := u.ID
	if adminArea && u.IsAdmin() {
		if v, err := strconv.ParseInt(r.FormValue("owner_id"), 10, 64); err == nil && v > 0 {
			ownerID = v
		}
	}
	owner, err := a.store.UserByID(ownerID)
	if err != nil {
		areaRedirect(w, r, "/blogs?err=error.bad_request")
		return
	}
	// Administrators can keep several publications under one account. Every
	// other account follows the policy an administrator configured: whether
	// it may create blogs at all, and how many it may own in total.
	if !owner.IsAdmin() {
		existing, _ := a.store.BlogsByOwner(owner.ID)
		if !owner.CanCreateBlogs {
			areaRedirect(w, r, "/blogs?err=error.blog_forbidden")
			return
		}
		if len(existing) >= owner.MaxBlogs {
			areaRedirect(w, r, "/blogs?err=error.blog_limit")
			return
		}
	}
	alias := strings.ToLower(strings.TrimSpace(r.FormValue("alias")))
	title := strings.TrimSpace(r.FormValue("title"))
	if !aliasAvailable(alias) || title == "" {
		areaRedirect(w, r, "/blogs?err=error.bad_request")
		return
	}
	if _, err := a.store.BlogByAlias(alias); err == nil {
		areaRedirect(w, r, "/blogs?err=error.slug_taken")
		return
	}
	b := &model.Blog{OwnerID: owner.ID, Alias: alias, Title: title,
		Description: strings.TrimSpace(r.FormValue("description")), Theme: "default",
		Language: a.defaultLang(), APEnabled: a.cfg.Federation.Enabled,
		CommentsEnabled:    formSwitch(r, "comments_enabled", true),
		CommentsGuest:      formSwitch(r, "comments_guest", false),
		CommentsModeration: formSwitch(r, "comments_moderation", true),
		CommentsSet:        true}
	if b.APEnabled {
		priv, pub, err := federation.GenerateKeyPair()
		if err == nil {
			b.APPrivateKey, b.APPublicKey = priv, pub
		}
	}
	if _, err := a.store.CreateBlog(b); err != nil {
		areaRedirect(w, r, "/blogs?err=error.server")
		return
	}
	a.invalidateAllPages(r)
	areaRedirect(w, r, "/blogs?ok=admin.saved")
}

func (a *App) adminBlogUpdate(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	b, err := a.store.BlogByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !a.canManageBlogArea(u, b, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		areaRedirect(w, r, "/blogs?err=error.required")
		return
	}
	b.Title = title
	b.Description = strings.TrimSpace(r.FormValue("description"))
	if th := r.FormValue("theme"); validThemeName(th) {
		b.Theme = th
	}
	css, ok := sanitizeCustomCSS(r.FormValue("custom_css"))
	if !ok {
		areaRedirect(w, r, "/blogs?err=error.bad_request")
		return
	}
	b.CustomCSS = css
	b.Language = r.FormValue("language")
	b.APEnabled = r.FormValue("ap_enabled") == "1"
	b.CommentsEnabled = formSwitch(r, "comments_enabled", b.CommentsEnabled)
	b.CommentsGuest = formSwitch(r, "comments_guest", b.CommentsGuest)
	b.CommentsModeration = formSwitch(r, "comments_moderation", b.CommentsModeration)
	b.CommentsSet = true
	if b.APEnabled && b.APPrivateKey == "" {
		priv, pub, err := federation.GenerateKeyPair()
		if err == nil {
			_ = a.store.SetBlogKeys(b.ID, priv, pub)
			b.APPrivateKey, b.APPublicKey = priv, pub
		}
	}
	if err := a.store.UpdateBlog(b); err != nil {
		areaRedirect(w, r, "/blogs?err=error.server")
		return
	}
	a.invalidateAllPages(r)
	areaRedirect(w, r, "/blogs?ok=admin.saved")
}

func (a *App) adminBlogDelete(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	b, err := a.store.BlogByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !a.canManageBlogArea(u, b, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	if err := a.store.DeleteBlog(b.ID); err != nil {
		a.log.Error("delete blog", "blog", b.ID, "err", err)
		areaRedirect(w, r, "/blogs?err=error.server")
		return
	}
	a.invalidateAllPages(r)
	areaRedirect(w, r, "/blogs?ok=admin.deleted")
}

// ---------- media ----------

func (a *App) adminMedia(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	page := pageParam(r)
	const per = 40
	var (
		media []*model.Media
		total int
		err   error
	)
	if adminArea {
		media, err = a.store.ListMedia((page-1)*per, per)
		total, _ = a.store.CountAll("media")
	} else {
		media, err = a.store.ListMediaByUploader(u.ID, (page-1)*per, per)
		total, _ = a.store.CountMediaByUploader(u.ID)
	}
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	a.render(w, r, 200, "admin_media", &Page{
		Title:      a.i18n.T(currentLang(r), "admin.media"),
		User:       u,
		Media:      media,
		Pagination: paginate(r, total, per, page),
	})
}

func (a *App) adminUpload(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	limit := int64(a.cfg.MaxUploadMB) << 20
	r.Body = http.MaxBytesReader(w, r.Body, limit+1<<20)
	if err := r.ParseMultipartForm(limit); err != nil {
		a.uploadError(w, r, "error.upload_size")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		a.uploadError(w, r, "error.bad_request")
		return
	}
	defer file.Close()
	relPath, key := a.saveImageFile(u, file, header)
	if key != "" {
		a.uploadError(w, r, key)
		return
	}
	wantJSON := r.URL.Query().Get("json") == "1" || strings.Contains(r.Header.Get("Accept"), "application/json")
	if wantJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"url": "/media/" + relPath, "path": relPath,
		})
		return
	}
	areaRedirect(w, r, "/media?ok=admin.saved")
}

// saveImageFile validates an uploaded image and stores it under the media
// directory plus the media table. It returns the relative media path, or an
// i18n error key when the upload is rejected.
func (a *App) saveImageFile(u *model.User, file multipart.File, header *multipart.FileHeader) (string, string) {
	limit := int64(a.cfg.MaxUploadMB) << 20
	if header.Size > limit {
		return "", "error.upload_size"
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	ctype := http.DetectContentType(head)
	ext := map[string]string{
		"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
		"image/webp": ".webp",
	}[ctype]
	if ext == "" && strings.HasSuffix(strings.ToLower(header.Filename), ".svg") {
		ext = ".svg"
		ctype = "image/svg+xml"
	}
	if ext == "" {
		return "", "error.upload_type"
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", "error.server"
	}
	now := time.Now().UTC()
	rel := filepath.Join(now.Format("2006"), now.Format("01"))
	dir := filepath.Join(a.cfg.MediaDir(), rel)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "error.server"
	}
	name, err := security.RandomToken(12)
	if err != nil {
		return "", "error.server"
	}
	cleanName := name + ext
	full := filepath.Join(dir, cleanName)
	dst, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return "", "error.server"
	}
	written, err := io.Copy(dst, io.LimitReader(file, limit+1))
	closeErr := dst.Close()
	if err != nil || closeErr != nil || written > limit {
		_ = os.Remove(full)
		return "", "error.upload_size"
	}
	relPath := filepath.ToSlash(filepath.Join(rel, cleanName))
	m := &model.Media{UploaderID: u.ID, Filename: header.Filename, Path: relPath, MIME: ctype, Size: written}
	if _, err := a.store.CreateMedia(m); err != nil {
		_ = os.Remove(full)
		return "", "error.server"
	}
	return relPath, ""
}

func (a *App) uploadError(w http.ResponseWriter, r *http.Request, key string) {
	if r.URL.Query().Get("json") == "1" || strings.Contains(r.Header.Get("Accept"), "application/json") {
		a.apiError(w, 400, a.i18n.T(currentLang(r), key))
		return
	}
	areaRedirect(w, r, "/media?err="+key)
}

func (a *App) adminMediaDelete(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	m, err := a.store.MediaByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !adminArea && m.UploaderID != u.ID {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	if _, err := a.store.DeleteMedia(id); err != nil {
		areaRedirect(w, r, "/media?err=error.server")
		return
	}
	_ = os.Remove(filepath.Join(a.cfg.MediaDir(), filepath.FromSlash(m.Path)))
	areaRedirect(w, r, "/media?ok=admin.deleted")
}

// ---------- settings ----------

func (a *App) adminSettings(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	settings, _ := a.store.Settings()
	a.render(w, r, 200, "admin_settings", &Page{
		Title:    a.i18n.T(currentLang(r), "admin.settings"),
		User:     u,
		Settings: settings,
	})
}

func (a *App) adminSettingsSave(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(int64(a.cfg.MaxUploadMB) << 20); err != nil {
			http.Redirect(w, r, "/admin/settings?err=error.upload_size", http.StatusSeeOther)
			return
		}
	} else if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/admin/settings?err=error.bad_request", http.StatusSeeOther)
		return
	}
	kv := map[string]string{
		"registration_open": checkbox(r, "registration_open"),
		"newsletter_auto":   checkbox(r, "newsletter_auto"),
	}
	// Site identity: name, description and logo (link to a media file or
	// upload a new image). Only fields present in the form are changed, so
	// older/partial forms keep the existing identity. Defaults are Blogfreely's.
	if vals, ok := r.Form["site_name"]; ok {
		siteName := strings.TrimSpace(vals[0])
		if siteName == "" || utf8.RuneCountInString(siteName) > 100 {
			http.Redirect(w, r, "/admin/settings?err=admin.invalid_site_name", http.StatusSeeOther)
			return
		}
		kv["site_name"] = siteName
	}
	if vals, ok := r.Form["site_description"]; ok {
		siteDesc := strings.TrimSpace(vals[0])
		if utf8.RuneCountInString(siteDesc) > 300 {
			http.Redirect(w, r, "/admin/settings?err=error.bad_request", http.StatusSeeOther)
			return
		}
		kv["site_description"] = siteDesc
	}
	logoChanged := false
	logo := strings.TrimSpace(r.FormValue("site_logo"))
	if r.FormValue("clear_logo") == "1" {
		logo = ""
		logoChanged = true
	} else if file, header, err := r.FormFile("logo_file"); err == nil {
		defer file.Close()
		if header != nil && header.Size > 0 {
			rel, key := a.saveImageFile(u, file, header)
			if key != "" {
				http.Redirect(w, r, "/admin/settings?err="+key, http.StatusSeeOther)
				return
			}
			logo = "/media/" + rel
			logoChanged = true
		}
	} else if _, ok := r.Form["site_logo"]; ok {
		logoChanged = true
	}
	if logoChanged {
		sanitized, ok := sanitizeSiteLogo(logo)
		if !ok {
			http.Redirect(w, r, "/admin/settings?err=admin.invalid_logo", http.StatusSeeOther)
			return
		}
		kv["site_logo"] = sanitized
	}
	for _, key := range []string{"registration_daily_limit", "daily_post_limit"} {
		n, err := strconv.Atoi(strings.TrimSpace(r.FormValue(key)))
		if err != nil || n < 0 {
			http.Redirect(w, r, "/admin/settings?err=admin.invalid_number", http.StatusSeeOther)
			return
		}
		kv[key] = strconv.Itoa(n)
	}
	if err := a.store.SetSettings(kv); err != nil {
		http.Redirect(w, r, "/admin/settings?err=error.server", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/settings?ok=admin.saved", http.StatusSeeOther)
}

func checkbox(r *http.Request, name string) string {
	if r.FormValue(name) == "1" {
		return "1"
	}
	return "0"
}

// formSwitch reads a checkbox that is accompanied by a hidden "0" fallback.
// When the field is absent altogether (older forms and API callers) the
// provided default is kept instead of silently turning the option off.
func formSwitch(r *http.Request, name string, def bool) bool {
	if err := r.ParseForm(); err != nil {
		return def
	}
	if _, ok := r.Form[name]; !ok {
		return def
	}
	return r.FormValue(name) == "1"
}
