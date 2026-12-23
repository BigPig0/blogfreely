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
		name = commentAuthorName(user)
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
	if user != nil && user.ID == post.AuthorID {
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

// canModerateComment reports whether the actor may moderate a comment:
// administrators can moderate any; a site user only comments on their own post.
func canModerateComment(adm *model.Admin, u *model.User, post *model.Post) bool {
	if adm != nil {
		return true
	}
	return u != nil && post != nil && post.AuthorID == u.ID
}

func (a *App) adminComments(w http.ResponseWriter, r *http.Request) {
	u, adm := a.areaActor(w, r)
	if u == nil && adm == nil {
		return
	}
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
	if adm != nil {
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
	a.render(w, r, 200, "admin_comments", &Page{
		Title:      a.i18n.T(currentLang(r), "admin.comments"),
		Comments:   comments,
		Pagination: paginate(r, total, per, page),
		Query:      status,
		Stats:      map[string]int{"pending": pending},
	})
}

func (a *App) adminCommentStatus(w http.ResponseWriter, r *http.Request) {
	u, adm := a.areaActor(w, r)
	if u == nil && adm == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := a.store.CommentByID(id)
	var post *model.Post
	if err == nil {
		post, err = a.store.PostByID(c.PostID)
	}
	if err != nil || !canModerateComment(adm, u, post) {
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
	u, adm := a.areaActor(w, r)
	if u == nil && adm == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := a.store.CommentByID(id)
	var post *model.Post
	if err == nil {
		post, err = a.store.PostByID(c.PostID)
	}
	if err != nil || !canModerateComment(adm, u, post) {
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
	u, adm := a.areaActor(w, r)
	if u == nil && adm == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	parent, err := a.store.CommentByID(id)
	var post *model.Post
	if err == nil {
		post, err = a.store.PostByID(parent.PostID)
	}
	if err != nil || !canModerateComment(adm, u, post) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	content := strings.TrimSpace(r.FormValue("content"))
	if content == "" {
		areaRedirect(w, r, "/comments?err=error.required")
		return
	}
	authorName, authorEmail := "", ""
	var userID int64
	if adm != nil {
		authorName = adm.Username
	} else {
		userID = u.ID
		authorName = commentAuthorName(u)
		authorEmail = u.Email
	}
	c := &model.Comment{
		PostID:      parent.PostID,
		ParentID:    parent.ID,
		UserID:      userID,
		AuthorName:  authorName,
		AuthorEmail: authorEmail,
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

// commentAuthorName is the public name shown for comments: the account
// nickname (display name, falling back to username). Posts use their blog
// title as the author name instead; user nicknames only appear on comments.
func commentAuthorName(u *model.User) string {
	if u == nil {
		return ""
	}
	return u.Name()
}

var linkPattern = regexp.MustCompile(`(?i)https?://|\bwww\.`)

// linkCount counts links in raw comment text. Markdown links without a
// scheme are rare enough that scheme links are a good spam signal.
func linkCount(s string) int {
	return len(linkPattern.FindAllString(s, -1))
}
