package app

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"blogfreely/internal/model"
)

func (a *App) commentPost(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("blog")
	ref := r.PathValue("id")
	var post *model.Post
	var err error
	if id, parseErr := strconv.ParseInt(ref, 10, 64); parseErr == nil && id > 0 {
		post, err = a.store.PostByID(id)
		if err == nil && !strings.EqualFold(post.BlogAlias, alias) {
			post, err = nil, fmt.Errorf("post does not belong to blog")
		}
	} else {
		// Old pages may still submit a slug to this route.
		post, err = a.store.PostBySlug(alias, ref)
	}
	if err != nil || post == nil || post.Status != "published" {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	back := post.Path()
	blog, err := a.store.BlogByID(post.BlogID)
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	if !blog.CommentsEnabled {
		http.Redirect(w, r, back+"?err=post.comment_closed", http.StatusSeeOther)
		return
	}
	ip := a.clientIP(r)
	if !a.limits.Allow("comment:"+ip, 5, 10*time.Minute) {
		http.Redirect(w, r, back+"?err=error.rate_limited", http.StatusSeeOther)
		return
	}
	// Honeypot: bots fill hidden fields. Pretend success without storing.
	if r.FormValue("website") != "" {
		http.Redirect(w, r, back+"?ok=post.comment_posted", http.StatusSeeOther)
		return
	}
	user := currentUser(r)
	if user == nil && !blog.CommentsGuest {
		http.Redirect(w, r, "/login?next="+urlQuery(back), http.StatusSeeOther)
		return
	}
	content := strings.TrimSpace(r.FormValue("content"))
	if content == "" {
		http.Redirect(w, r, back+"?err=error.required", http.StatusSeeOther)
		return
	}
	if utf8.RuneCountInString(content) > 8000 {
		content = string([]rune(content)[:8000])
	}
	name, email, website := "", "", ""
	if user != nil {
		ident, ok := a.commentIdentity(r, user, blog)
		if !ok {
			http.Redirect(w, r, back+"?err=error.forbidden", http.StatusSeeOther)
			return
		}
		name = commentAuthorName(user, ident)
		email = user.Email
	} else {
		name = strings.TrimSpace(r.FormValue("author_name"))
		email = strings.ToLower(strings.TrimSpace(r.FormValue("author_email")))
		website = strings.TrimSpace(r.FormValue("author_url"))
		if name == "" || !validEmail(email) {
			http.Redirect(w, r, back+"?err=error.required", http.StatusSeeOther)
			return
		}
	}
	if name == "" {
		name = "Anonymous"
	}
	var parentID int64
	if v := r.FormValue("parent_id"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 && a.store.ParentBelongsToPost(n, post.ID) {
			parentID = n
		}
	}
	htmlBody := a.md.RenderComment(content)
	// A double submit from the same address should not create two comments.
	if user == nil {
		since := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
		if dup, err := a.store.DuplicateComment(post.ID, ip, htmlBody, since); err == nil && dup {
			http.Redirect(w, r, back+"?ok=post.comment_posted", http.StatusSeeOther)
			return
		}
	}
	status := "approved"
	if blog.CommentsModeration {
		status = "pending"
	}
	// Guests who paste a link farm are almost always spammers. Hold the
	// comment for review instead of publishing it.
	if user == nil && linkCount(content) > 3 {
		status = "spam"
	}
	if user != nil && (user.IsAdmin() || user.ID == post.AuthorID) {
		status = "approved"
	}
	c := &model.Comment{
		PostID:      post.ID,
		ParentID:    parentID,
		AuthorName:  trim(name, 80),
		AuthorEmail: trim(email, 200),
		AuthorURL:   trim(website, 300),
		Content:     htmlBody,
		Status:      status,
		IP:          ip,
		UserAgent:   trim(r.UserAgent(), 300),
	}
	if user != nil {
		c.UserID = user.ID
	}
	id, err := a.store.CreateComment(c)
	if err != nil {
		a.log.Error("create comment", "err", err)
		http.Redirect(w, r, back+"?err=error.server", http.StatusSeeOther)
		return
	}
	c.ID = id
	if status == "approved" {
		a.notifyComment(post, c)
	}
	a.invalidateBlogPages(r, post.BlogAlias)
	okKey := "post.comment_posted"
	if status != "approved" {
		okKey = "post.comment_pending"
	}
	http.Redirect(w, r, fmt.Sprintf("%s?ok=%s#comment-%d", back, okKey, id), http.StatusSeeOther)
}

func (a *App) notifyComment(post *model.Post, c *model.Comment) {
	if !a.mail.Enabled() {
		return
	}
	author, err := a.store.UserByID(post.AuthorID)
	if err != nil || author.Email == "" {
		return
	}
	if c.AuthorEmail != "" && strings.EqualFold(author.Email, c.AuthorEmail) {
		return
	}
	link := a.abs(post.Path() + "#comment-" + strconv.FormatInt(c.ID, 10))
	subject := "New comment on " + post.Title
	body := fmt.Sprintf("<p><strong>%s</strong> commented on <a href=\"%s\">%s</a>:</p><blockquote>%s</blockquote>",
		templateEscape(c.AuthorName), templateEscape(link), templateEscape(post.Title), c.Content)
	text := c.AuthorName + " commented on " + post.Title + "\n" + link
	go func() {
		if err := a.mail.Send(author.Email, subject, body, text, nil); err != nil {
			a.log.Warn("comment notification", "err", err)
		}
	}()
}

func templateEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// canModerate checks whether user may edit/delete a comment.
func (a *App) canModerate(user *model.User, c *model.Comment) bool {
	if user == nil || c == nil {
		return false
	}
	if user.IsAdmin() {
		return true
	}
	post, err := a.store.PostByID(c.PostID)
	return err == nil && post.AuthorID == user.ID
}

func (a *App) canModerateArea(user *model.User, c *model.Comment, adminArea bool) bool {
	if adminArea {
		return a.canModerate(user, c)
	}
	if user == nil || c == nil {
		return false
	}
	post, err := a.store.PostByID(c.PostID)
	return err == nil && post.AuthorID == user.ID
}

func (a *App) adminComments(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	status := r.URL.Query().Get("status")
	if status != "pending" && status != "approved" && status != "spam" {
		status = ""
	}
	page := pageParam(r)
	const per = 30
	var (
		comments []*model.Comment
		total    int
		pending  int
		err      error
	)
	if adminArea {
		comments, err = a.store.ListComments(status, (page-1)*per, per)
		total, _ = a.store.CountComments(status)
		pending, _ = a.store.CountComments("pending")
	} else {
		comments, err = a.store.ListCommentsByAuthor(u.ID, status, (page-1)*per, per)
		total, _ = a.store.CountCommentsByAuthor(u.ID, status)
		pending, _ = a.store.CountCommentsByAuthor(u.ID, "pending")
	}
	if err != nil {
		a.renderError(w, r, 500, "error.server")
		return
	}
	identities, _ := a.store.BlogsByOwner(u.ID)
	a.render(w, r, 200, "admin_comments", &Page{
		Title:      a.i18n.T(currentLang(r), "admin.comments"),
		Comments:   comments,
		Identities: identities,
		Pagination: paginate(r, total, per, page),
		Query:      status,
		Stats:      map[string]int{"pending": pending},
	})
}

func (a *App) adminCommentStatus(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := a.store.CommentByID(id)
	if err != nil || !a.canModerateArea(u, c, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	status := r.FormValue("status")
	if status != "pending" && status != "approved" && status != "spam" {
		areaRedirect(w, r, "/comments?err=error.bad_request")
		return
	}
	wasApproved := c.Status == "approved"
	if err := a.store.SetCommentStatus(id, status); err != nil {
		areaRedirect(w, r, "/comments?err=error.server")
		return
	}
	if post, err := a.store.PostByID(c.PostID); err == nil {
		a.invalidateBlogPages(r, post.BlogAlias)
		if status == "approved" && !wasApproved {
			a.notifyComment(post, c)
		}
	}
	areaRedirect(w, r, "/comments?ok=admin.saved")
}

func (a *App) adminCommentDelete(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := a.store.CommentByID(id)
	if err != nil || !a.canModerateArea(u, c, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	_ = a.store.DeleteComment(id)
	if post, err := a.store.PostByID(c.PostID); err == nil {
		a.invalidateBlogPages(r, post.BlogAlias)
	}
	areaRedirect(w, r, "/comments?ok=admin.deleted")
}

func (a *App) adminCommentReply(w http.ResponseWriter, r *http.Request) {
	u := a.areaUser(w, r)
	if u == nil {
		return
	}
	adminArea := isAdminArea(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	parent, err := a.store.CommentByID(id)
	if err != nil || !a.canModerateArea(u, parent, adminArea) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	content := strings.TrimSpace(r.FormValue("content"))
	if content == "" {
		areaRedirect(w, r, "/comments?err=error.required")
		return
	}
	post, _ := a.store.PostByID(parent.PostID)
	var postBlog *model.Blog
	if post != nil {
		postBlog, _ = a.store.BlogByID(post.BlogID)
	}
	ident, ok := a.commentIdentity(r, u, postBlog)
	if !ok {
		areaRedirect(w, r, "/comments?err=error.forbidden")
		return
	}
	c := &model.Comment{
		PostID:      parent.PostID,
		ParentID:    parent.ID,
		UserID:      u.ID,
		AuthorName:  commentAuthorName(u, ident),
		AuthorEmail: u.Email,
		Content:     a.md.RenderComment(content),
		Status:      "approved",
	}
	if _, err := a.store.CreateComment(c); err != nil {
		areaRedirect(w, r, "/comments?err=error.server")
		return
	}
	if post != nil {
		a.invalidateBlogPages(r, post.BlogAlias)
		a.notifyComment(post, c)
	}
	areaRedirect(w, r, "/comments?ok=admin.saved")
}

// commentIdentity resolves the blog name a signed-in commenter wants to use.
// An explicitly submitted blog_id must belong to the user; otherwise the form
// default is the post's own blog (when owned) or the user's first blog.
func (a *App) commentIdentity(r *http.Request, u *model.User, postBlog *model.Blog) (*model.Blog, bool) {
	identities, _ := a.store.BlogsByOwner(u.ID)
	if raw := strings.TrimSpace(r.FormValue("blog_id")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return nil, false
		}
		b := pickOwnedBlog(identities, id, "")
		if b == nil {
			return nil, false
		}
		return b, true
	}
	return defaultCommentBlog(u, identities, postBlog), true
}

// pickOwnedBlog finds one of the user's blogs by id or alias. It only ever
// considers blogs the user owns, so a forged form value cannot borrow another
// account's name.
func pickOwnedBlog(blogs []*model.Blog, id int64, alias string) *model.Blog {
	for _, b := range blogs {
		if id > 0 && b.ID == id {
			return b
		}
		if alias != "" && strings.EqualFold(b.Alias, alias) {
			return b
		}
	}
	return nil
}

// defaultCommentBlog prefers the blog the commented post belongs to when the
// user owns it, otherwise the user's first blog.
func defaultCommentBlog(user *model.User, blogs []*model.Blog, postBlog *model.Blog) *model.Blog {
	if user != nil && postBlog != nil && postBlog.OwnerID == user.ID {
		for _, b := range blogs {
			if b.ID == postBlog.ID {
				return b
			}
		}
	}
	if len(blogs) > 0 {
		return blogs[0]
	}
	return nil
}

// commentAuthorName is the public author name: the blog title, falling back
// to the account name only for accounts that own no blog.
func commentAuthorName(u *model.User, b *model.Blog) string {
	if b != nil && strings.TrimSpace(b.Title) != "" {
		return strings.TrimSpace(b.Title)
	}
	if u != nil {
		return u.Name()
	}
	return ""
}

var linkPattern = regexp.MustCompile(`(?i)https?://|\bwww\.`)

// linkCount counts links in raw comment text. Markdown links without a
// scheme are rare enough that scheme links are a good spam signal.
func linkCount(s string) int {
	return len(linkPattern.FindAllString(s, -1))
}
