package app

import (
	"net/http"
	"strconv"
)

// followBlog lets a signed-in reader subscribe to a blog's new posts.
func (a *App) followBlog(w http.ResponseWriter, r *http.Request) {
	a.toggleFollow(w, r, true)
}

func (a *App) unfollowBlog(w http.ResponseWriter, r *http.Request) {
	a.toggleFollow(w, r, false)
}

func (a *App) toggleFollow(w http.ResponseWriter, r *http.Request, follow bool) {
	u := a.requireUser(w, r)
	if u == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	blog, err := a.store.BlogByID(id)
	if err != nil {
		a.renderError(w, r, 404, "error.not_found")
		return
	}
	if blog.OwnerID != u.ID {
		if follow {
			err = a.store.FollowBlog(u.ID, blog.ID)
		} else {
			err = a.store.UnfollowBlog(u.ID, blog.ID)
		}
		if err != nil {
			a.renderError(w, r, 500, "error.server")
			return
		}
	}
	next := a.stripBasePath(sanitizeNext(r.FormValue("next")))
	if next == "" {
		next = "/" + blog.Alias + "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}
