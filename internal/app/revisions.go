package app

import (
	"net/http"
	"strconv"

	"blogfreely/internal/model"
)

// adminPostRevisions shows a post's edit history.
func (a *App) adminPostRevisions(w http.ResponseWriter, r *http.Request) {
	u, adm := a.areaActor(w, r)
	if u == nil && adm == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !canModeratePost(adm, u, p) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	revisions, err := a.store.ListRevisions(p.ID)
	if err != nil {
		a.log.Error("list post revisions", "post", p.ID, "err", err)
		a.renderError(w, r, 500, "error.server")
		return
	}
	a.render(w, r, 200, "admin_revisions", &Page{
		Title:     a.i18n.T(currentLang(r), "admin.revisions"),
		Post:      p,
		Revisions: revisions,
	})
}

// adminPostRevisionRestore writes an old revision back to the post. The
// current content is saved first, so a restore can itself be undone.
func (a *App) adminPostRevisionRestore(w http.ResponseWriter, r *http.Request) {
	u, adm := a.areaActor(w, r)
	if u == nil && adm == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	revisionID, _ := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if !canModeratePost(adm, u, p) {
		a.renderError(w, r, 403, "error.forbidden")
		return
	}
	rev, err := a.store.PostRevisionByID(p.ID, revisionID)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	var revAuthor int64
	if u != nil {
		revAuthor = u.ID
	}
	if err := a.store.SaveRevision(&model.PostRevision{
		PostID: p.ID, AuthorID: revAuthor, Title: p.Title, Summary: p.Summary,
		ContentMD: p.ContentMD, ContentHTML: p.ContentHTML, ContentText: p.ContentText,
	}); err != nil {
		a.log.Warn("save post revision before restore", "post", p.ID, "err", err)
	}
	p.Title = rev.Title
	p.Summary = rev.Summary
	p.ContentMD = rev.ContentMD
	p.ContentHTML = rev.ContentHTML
	p.ContentText = rev.ContentText
	if err := a.store.UpdatePost(p); err != nil {
		a.log.Error("restore post revision", "post", p.ID, "err", err)
		a.renderError(w, r, 500, "error.server")
		return
	}
	if blog, err := a.store.BlogByID(p.BlogID); err == nil {
		p.BlogAlias = blog.Username
		p.BlogTitle = blog.Name()
		p.AuthorName = blog.Name()
		a.invalidateBlogPages(r, blog.Username)
		if p.Status == "published" {
			a.onPostPublished(r, p, blog, false)
		}
	}
	areaRedirect(w, r, "/posts/"+strconv.FormatInt(p.ID, 10)+"/edit?ok=admin.revision_restored")
}
