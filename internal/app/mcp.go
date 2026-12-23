package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"blogfreely/internal/db"
	"blogfreely/internal/i18n"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

// MCP (Model Context Protocol) service: JSON-RPC 2.0 over HTTP at POST /mcp
// (Streamable HTTP transport, stateless; responses are plain JSON). Agents
// authenticate with a user's API token (created in the profile page) as
// "Authorization: Bearer <token>" and act as that user: their blog quota,
// post limits and permissions apply.

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

var mcpProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
}

func mcpWrite(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func mcpToolText(text string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": false,
	}
}

func mcpToolError(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	}
}

func mcpArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func mcpJSON(v any) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(data)
}

// mcpMethodNotAllowed answers GET/DELETE /mcp: this server is stateless and
// does not open server-initiated SSE streams or sessions.
func (a *App) mcpMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST /mcp"})
}

// bearerToken extracts the API token from an Authorization header.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if after, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(after)
	}
	if after, ok := strings.CutPrefix(h, "Token "); ok {
		return strings.TrimSpace(after)
	}
	return ""
}

// mcpAuth authenticates an MCP request from the separate account systems:
// a site user token or a back-office administrator token.
func (a *App) mcpAuth(r *http.Request) (*model.User, *model.Admin) {
	token := bearerToken(r)
	if token == "" {
		return nil, nil
	}
	if adm, err := a.store.AdminByAPIToken(security.TokenHash(token)); err == nil && adm != nil {
		return nil, adm
	}
	u, err := a.store.UserByAPIToken(security.TokenHash(token))
	if err != nil || u == nil || u.Status != "active" {
		return nil, nil
	}
	return u, nil
}

func (a *App) mcpPost(w http.ResponseWriter, r *http.Request) {
	u, adm := a.mcpAuth(r)
	if u == nil && adm == nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="blogfreely"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "authentication required: send an API token as Authorization: Bearer <token>"})
		return
	}
	var req mcpRPCRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		mcpWrite(w, http.StatusBadRequest, mcpRPCResponse{
			JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &mcpRPCError{Code: -32700, Message: "parse error"}})
		return
	}
	// Notifications (no id) get no JSON-RPC response.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := mcpRPCResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = a.mcpInitializeResult(req.Params)
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpTools(u, adm)}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			resp.Error = &mcpRPCError{Code: -32602, Message: "invalid params"}
		} else if !mcpKnownTool(u, adm, params.Name) {
			resp.Error = &mcpRPCError{Code: -32602, Message: "unknown tool: " + params.Name}
		} else {
			text, isErr := a.mcpCallTool(u, adm, r, params.Name, params.Arguments)
			if isErr {
				resp.Result = mcpToolError(text)
			} else {
				resp.Result = mcpToolText(text)
			}
		}
	default:
		resp.Error = &mcpRPCError{Code: -32601, Message: "method not found"}
	}
	mcpWrite(w, http.StatusOK, resp)
}

func (a *App) mcpInitializeResult(raw json.RawMessage) map[string]any {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = mcpArgs(raw, &params)
	version := "2025-03-26"
	if mcpProtocolVersions[params.ProtocolVersion] {
		version = params.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": "blogfreely", "version": "1.0.0"},
		"instructions": "Tools for publishing posts and comments on this blogfreely site. " +
			"Each account is its own profile: call list_blogs to see your username/blog alias, " +
			"then create_post (blog may be omitted or set to your own username).",
	}
}

func mcpTools(u *model.User, adm *model.Admin) []map[string]any {
	if adm != nil {
		return []map[string]any{mcpCreateUserTool()}
	}
	tools := []map[string]any{
		{
			"name":        "list_blogs",
			"description": "List the blogs the authenticated user can publish to (alias, title, url).",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "list_posts",
			"description": "List posts written by the authenticated user, optionally filtered by blog alias and status.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"blog":   map[string]any{"type": "string", "description": "Blog alias (omit to list across all own posts)"},
					"status": map[string]any{"type": "string", "enum": []string{"published", "draft"}},
					"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 20},
				},
			},
		},
		{
			"name":        "get_post",
			"description": "Get one of the authenticated user's posts in full (Markdown content), by id or by blog alias + slug.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":   map[string]any{"type": "integer", "description": "Post id"},
					"blog": map[string]any{"type": "string", "description": "Blog alias (with slug)"},
					"slug": map[string]any{"type": "string", "description": "Post slug (with blog)"},
				},
			},
		},
		{
			"name":        "create_post",
			"description": "Publish a new post (Markdown). blog may be omitted when the user has a single blog.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"title", "content"},
				"properties": map[string]any{
					"blog":    map[string]any{"type": "string", "description": "Blog alias (optional if the user has one blog)"},
					"title":   map[string]any{"type": "string"},
					"content": map[string]any{"type": "string", "description": "Post body in Markdown"},
					"summary": map[string]any{"type": "string"},
					"slug":    map[string]any{"type": "string", "description": "Custom slug (default derived from title)"},
					"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"status":  map[string]any{"type": "string", "enum": []string{"published", "draft"}, "default": "published"},
					"pinned":  map[string]any{"type": "boolean"},
				},
			},
		},
		{
			"name":        "update_post",
			"description": "Update fields of one of the authenticated user's posts. Only provided fields change.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id":      map[string]any{"type": "integer"},
					"title":   map[string]any{"type": "string"},
					"content": map[string]any{"type": "string", "description": "New body in Markdown"},
					"summary": map[string]any{"type": "string"},
					"status":  map[string]any{"type": "string", "enum": []string{"published", "draft"}},
					"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"pinned":  map[string]any{"type": "boolean"},
				},
			},
		},
		{
			"name":        "delete_post",
			"description": "Delete one of the authenticated user's posts by id.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{"type": "integer"},
				},
			},
		},
		{
			"name":        "create_comment",
			"description": "Post a comment under a published post identified by blog alias and slug. The author name is the authenticated user's nickname.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"blog", "slug", "content"},
				"properties": map[string]any{
					"blog":      map[string]any{"type": "string"},
					"slug":      map[string]any{"type": "string"},
					"content":   map[string]any{"type": "string", "description": "Comment text (Markdown accepted)"},
					"parent_id": map[string]any{"type": "integer", "description": "Reply to this comment id"},
				},
			},
		},
		{
			"name":        "list_comments",
			"description": "List approved comments of a published post by blog alias and slug.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"blog", "slug"},
				"properties": map[string]any{
					"blog": map[string]any{"type": "string"},
					"slug": map[string]any{"type": "string"},
				},
			},
		},
	}
	_ = u
	return tools
}

// mcpCreateUserTool is exposed only to back-office administrator tokens.
func mcpCreateUserTool() map[string]any {
	return map[string]any{
		"name":        "create_user",
		"description": "Administrator only: create a site user account. Each account is its own profile/blog: username is the URL alias, display_name is the profile/blog name.",
		"inputSchema": map[string]any{
			"type":     "object",
			"required": []string{"username", "email", "password"},
			"properties": map[string]any{
				"username":     map[string]any{"type": "string", "description": "Login username and public URL alias (letters, digits, hyphen or underscore)"},
				"email":        map[string]any{"type": "string"},
				"password":     map[string]any{"type": "string", "minLength": 8},
				"display_name": map[string]any{"type": "string", "description": "Profile/blog name (nickname); defaults to username"},
				"description":  map[string]any{"type": "string", "description": "Profile/blog description"},
				"language":     map[string]any{"type": "string", "enum": []string{"zh-CN", "en"}, "description": "Profile language; defaults to the site default"},
			},
		},
	}
}

func mcpKnownTool(u *model.User, adm *model.Admin, name string) bool {
	for _, t := range mcpTools(u, adm) {
		if t["name"] == name {
			return true
		}
	}
	return false
}

// mcpCallTool runs one tool as the authenticated site user or administrator.
// It returns the text result and whether the call failed at the tool level.
func (a *App) mcpCallTool(u *model.User, adm *model.Admin, r *http.Request, name string, raw json.RawMessage) (string, bool) {
	if adm != nil {
		if name != "create_user" {
			return "forbidden: administrator tokens can only call create_user", true
		}
		if !a.limits.Allow("api-write:admin:"+strconv.FormatInt(adm.ID, 10), 60, time.Minute) {
			return "rate limit exceeded", true
		}
		text, err := a.mcpCreateUser(adm, r, raw)
		if err != nil {
			return err.Error(), true
		}
		return text, false
	}
	if u == nil {
		return "authentication required", true
	}
	switch name {
	case "create_post", "update_post", "delete_post", "create_comment":
		if !a.limits.Allow("api-write:"+strconv.FormatInt(u.ID, 10), 60, time.Minute) {
			return "rate limit exceeded", true
		}
	}
	if name == "create_comment" && !a.limits.Allow("comment:"+a.clientIP(r), 5, 10*time.Minute) {
		return "rate limit exceeded", true
	}
	var (
		text string
		err  error
	)
	switch name {
	case "list_blogs":
		text, err = a.mcpListBlogs(u, raw)
	case "list_posts":
		text, err = a.mcpListPosts(u, raw)
	case "get_post":
		text, err = a.mcpGetPost(u, raw)
	case "create_post":
		text, err = a.mcpCreatePost(u, r, raw)
	case "update_post":
		text, err = a.mcpUpdatePost(u, r, raw)
	case "delete_post":
		text, err = a.mcpDeletePost(u, r, raw)
	case "create_comment":
		text, err = a.mcpCreateComment(u, r, raw)
	case "list_comments":
		text, err = a.mcpListComments(raw)
	default:
		return "unknown tool: " + name, true
	}
	if err != nil {
		return err.Error(), true
	}
	return text, false
}

func (a *App) mcpCreateUser(adm *model.Admin, r *http.Request, raw json.RawMessage) (string, error) {
	if adm == nil {
		return "", fmt.Errorf("forbidden: administrator only")
	}
	var in struct {
		Username    string `json:"username"`
		Email       string `json:"email"`
		Password    string `json:"password"`
		DisplayName string `json:"display_name"`
		Description string `json:"description"`
		Language    string `json:"language"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	username := strings.TrimSpace(in.Username)
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if !aliasAvailable(username) || !validEmail(email) || len(in.Password) < 8 {
		return "", fmt.Errorf("username, valid email and a password of at least 8 characters are required")
	}
	display := trim(in.DisplayName, 80)
	if display == "" {
		display = username
	}
	language := a.defaultLang()
	if strings.TrimSpace(in.Language) != "" {
		language = i18n.Normalize(in.Language)
	}
	if _, err := a.store.UserByUsername(username); err == nil {
		return "", fmt.Errorf("username %q is already taken", username)
	}
	if _, err := a.store.UserByEmail(email); err == nil {
		return "", fmt.Errorf("email is already registered")
	}
	hash, err := security.HashPassword(in.Password)
	if err != nil {
		return "", fmt.Errorf("could not hash password")
	}
	newUser := &model.User{
		Username: username, Email: email, PasswordHash: hash, DisplayName: display,
		Description: trim(in.Description, 500), Role: "author", Status: "active",
		Language: language, EmailVerified: true, CreatedByAdmin: true,
	}
	if err := a.initNewUserProfile(newUser); err != nil {
		return "", fmt.Errorf("could not create profile")
	}
	id, err := a.store.CreateUser(newUser)
	if err != nil {
		if db.IsUnique(err) {
			return "", fmt.Errorf("username or email already exists")
		}
		return "", fmt.Errorf("could not create user")
	}
	a.invalidateAllPages(r)
	profile := map[string]any{
		"id": id, "alias": username, "title": display, "description": newUser.Description,
		"url": "/" + username + "/",
	}
	return mcpJSON(map[string]any{
		"id": id, "username": username, "email": email, "display_name": display,
		"description": newUser.Description, "role": "author", "language": language,
		"blog": profile,
	}), nil
}

// mcpResolveBlog resolves a blog alias argument: empty picks the user's
// single blog; a foreign blog is rejected.
func (a *App) mcpResolveBlog(u *model.User, alias string) (*model.Blog, error) {
	alias = strings.TrimSpace(alias)
	profile, err := a.store.BlogByID(u.ID)
	if err != nil || profile == nil {
		return nil, fmt.Errorf("profile not found for this account")
	}
	if alias != "" && !strings.EqualFold(alias, profile.Username) {
		return nil, fmt.Errorf("forbidden: %q is not your profile (your username is %q)", alias, profile.Username)
	}
	return profile, nil
}

func (a *App) mcpListBlogs(u *model.User, _ json.RawMessage) (string, error) {
	profile, err := a.store.BlogByID(u.ID)
	if err != nil {
		return "[]", nil
	}
	return mcpJSON([]map[string]any{{
		"id": profile.ID, "alias": profile.Username, "title": profile.Name(),
		"description": profile.Description, "url": "/" + profile.Username + "/",
	}}), nil
}

func (a *App) mcpListPosts(u *model.User, raw json.RawMessage) (string, error) {
	var in struct {
		Blog   string `json:"blog"`
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	var (
		posts []*model.Post
		err   error
	)
	if strings.TrimSpace(in.Blog) != "" {
		var b *model.Blog
		b, err = a.mcpResolveBlog(u, in.Blog)
		if err == nil {
			posts, err = a.store.ListPosts(b.ID, in.Status, 0, 0, limit)
		}
	} else {
		posts, err = a.store.ListPosts(0, in.Status, u.ID, 0, limit)
	}
	if err != nil {
		return "", err
	}
	out := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		out = append(out, map[string]any{
			"id": p.ID, "blog": p.BlogAlias, "slug": p.Slug, "title": p.Title,
			"status": p.Status, "pinned": p.Pinned, "tags": p.Tags,
			"url":        p.Path(),
			"updated_at": p.UpdatedAt,
		})
	}
	return mcpJSON(out), nil
}

func (a *App) mcpGetPost(u *model.User, raw json.RawMessage) (string, error) {
	var in struct {
		ID   int64  `json:"id"`
		Blog string `json:"blog"`
		Slug string `json:"slug"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	var (
		p   *model.Post
		err error
	)
	if in.ID > 0 {
		p, err = a.store.PostByID(in.ID)
	} else if in.Blog != "" && in.Slug != "" {
		p, err = a.store.PostBySlug(in.Blog, in.Slug)
	} else {
		return "", fmt.Errorf("provide id or blog+slug")
	}
	if err != nil || p == nil {
		return "", fmt.Errorf("post not found")
	}
	if !a.canEditPost(u, p) {
		return "", fmt.Errorf("forbidden: post does not belong to this account")
	}
	return mcpJSON(map[string]any{
		"id": p.ID, "blog": p.BlogAlias, "slug": p.Slug, "title": p.Title,
		"summary": p.Summary, "content": p.ContentMD, "status": p.Status,
		"tags": p.Tags, "pinned": p.Pinned, "url": p.Path(),
		"published_at": p.PublishedAt, "created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
	}), nil
}

func (a *App) mcpCreatePost(u *model.User, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		Blog    string   `json:"blog"`
		Title   string   `json:"title"`
		Content string   `json:"content"`
		Summary string   `json:"summary"`
		Slug    string   `json:"slug"`
		Tags    []string `json:"tags"`
		Status  string   `json:"status"`
		Pinned  bool     `json:"pinned"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return "", fmt.Errorf("title is required")
	}
	if strings.TrimSpace(in.Content) == "" {
		return "", fmt.Errorf("content is required")
	}
	blog, err := a.mcpResolveBlog(u, in.Blog)
	if err != nil {
		return "", err
	}
	if a.postQuotaReached(u) {
		return "", fmt.Errorf("daily post limit reached")
	}
	status := "published"
	switch in.Status {
	case "", "published":
	case "draft":
		status = "draft"
	default:
		return "", fmt.Errorf("status must be published or draft")
	}
	slug := strings.TrimSpace(in.Slug)
	if slug == "" {
		slug = slugify(title)
	}
	if !validPostSlug(slug) {
		return "", fmt.Errorf("slug may only contain lowercase letters, numbers and hyphens")
	}
	slug = a.uniqueSlug(u.ID, slug, 0)
	html, text := a.md.Render(in.Content)
	p := &model.Post{
		BlogID: u.ID, AuthorID: u.ID, Slug: slug, Title: title,
		Summary: strings.TrimSpace(in.Summary), ContentMD: in.Content,
		ContentHTML: html, ContentText: text, Status: status, Pinned: in.Pinned,
	}
	if status == "published" {
		p.PublishedAt = time.Now().UTC().Format(time.RFC3339)
	}
	id, err := a.store.CreatePost(p)
	if err != nil {
		return "", fmt.Errorf("could not create post")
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
	return mcpJSON(map[string]any{
		"id": id, "blog": u.Username, "slug": slug, "title": title,
		"status": status, "url": p.Path(),
	}), nil
}

func (a *App) mcpUpdatePost(u *model.User, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		ID      int64     `json:"id"`
		Title   *string   `json:"title"`
		Content *string   `json:"content"`
		Summary *string   `json:"summary"`
		Status  *string   `json:"status"`
		Tags    *[]string `json:"tags"`
		Pinned  *bool     `json:"pinned"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	if in.ID <= 0 {
		return "", fmt.Errorf("id is required")
	}
	p, err := a.store.PostByID(in.ID)
	if err != nil || p == nil {
		return "", fmt.Errorf("post not found")
	}
	if !a.canEditPost(u, p) {
		return "", fmt.Errorf("forbidden: post does not belong to this account")
	}
	wasPublished := p.Status == "published"
	oldPath := p.Path()
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return "", fmt.Errorf("title must not be empty")
		}
		p.Title = title
	}
	if in.Content != nil {
		p.ContentMD = *in.Content
	}
	if in.Summary != nil {
		p.Summary = strings.TrimSpace(*in.Summary)
	}
	if in.Status != nil {
		switch *in.Status {
		case "published":
			p.Status = "published"
		case "draft":
			p.Status = "draft"
		default:
			return "", fmt.Errorf("status must be published or draft")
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
		return "", fmt.Errorf("could not update post")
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
	return mcpJSON(map[string]any{
		"id": p.ID, "blog": p.BlogAlias, "slug": p.Slug, "title": p.Title,
		"status": p.Status, "pinned": p.Pinned,
		"url": p.Path(),
	}), nil
}

func (a *App) mcpDeletePost(u *model.User, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		ID int64 `json:"id"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	if in.ID <= 0 {
		return "", fmt.Errorf("id is required")
	}
	p, err := a.store.PostByID(in.ID)
	if err != nil || p == nil {
		return "", fmt.Errorf("post not found")
	}
	if !a.canEditPost(u, p) {
		return "", fmt.Errorf("forbidden: post does not belong to this account")
	}
	if p.APID != "" {
		if blog, err := a.store.BlogByID(p.AuthorID); err == nil {
			a.federateDelete(p, blog)
		}
	}
	_ = a.store.DeletePost(in.ID)
	a.invalidateBlogPages(r, p.BlogAlias)
	a.indexNowPing(a.abs(p.Path()))
	return mcpJSON(map[string]any{"deleted": true, "id": in.ID}), nil
}

func (a *App) mcpCreateComment(u *model.User, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		Blog     string `json:"blog"`
		Slug     string `json:"slug"`
		Content  string `json:"content"`
		ParentID int64  `json:"parent_id"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	alias := strings.TrimSpace(in.Blog)
	slug := strings.TrimSpace(in.Slug)
	if alias == "" || slug == "" {
		return "", fmt.Errorf("blog and slug are required")
	}
	post, err := a.store.PostBySlug(alias, slug)
	if err != nil || post == nil || post.Status != "published" {
		return "", fmt.Errorf("published post %s/%s not found", alias, slug)
	}
	blog, err := a.store.BlogByID(post.BlogID)
	if err != nil {
		return "", fmt.Errorf("could not load blog")
	}
	if !blog.CommentsEnabled {
		return "", fmt.Errorf("comments are disabled on this blog")
	}
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return "", fmt.Errorf("content is required")
	}
	if utf8.RuneCountInString(content) > 8000 {
		content = string([]rune(content)[:8000])
	}
	var parentID int64
	if in.ParentID > 0 && a.store.ParentBelongsToPost(in.ParentID, post.ID) {
		parentID = in.ParentID
	}
	htmlBody := a.md.RenderComment(content)
	status := "approved"
	if blog.CommentsModeration {
		status = "pending"
	}
	if u.ID == post.AuthorID {
		status = "approved"
	}
	c := &model.Comment{
		PostID: post.ID, ParentID: parentID, UserID: u.ID,
		AuthorName: trim(commentAuthorName(u), 80), AuthorEmail: trim(u.Email, 200),
		Content: htmlBody, Status: status, IP: "mcp", UserAgent: "mcp",
	}
	id, err := a.store.CreateComment(c)
	if err != nil {
		return "", fmt.Errorf("could not create comment")
	}
	c.ID = id
	if status == "approved" {
		a.notifyComment(post, c)
	}
	a.invalidateBlogPages(r, post.BlogAlias)
	return mcpJSON(map[string]any{
		"id": id, "status": status,
		"url": fmt.Sprintf("%s#comment-%d", post.Path(), id),
	}), nil
}

func (a *App) mcpListComments(raw json.RawMessage) (string, error) {
	var in struct {
		Blog string `json:"blog"`
		Slug string `json:"slug"`
	}
	if err := mcpArgs(raw, &in); err != nil {
		return "", fmt.Errorf("invalid arguments: %v", err)
	}
	alias := strings.TrimSpace(in.Blog)
	slug := strings.TrimSpace(in.Slug)
	if alias == "" || slug == "" {
		return "", fmt.Errorf("blog and slug are required")
	}
	post, err := a.store.PostBySlug(alias, slug)
	if err != nil || post == nil {
		return "", fmt.Errorf("post %s/%s not found", alias, slug)
	}
	comments, err := a.store.ApprovedCommentsForPost(post.ID)
	if err != nil {
		return "", err
	}
	out := make([]map[string]any, 0, len(comments))
	for _, c := range comments {
		out = append(out, map[string]any{
			"id": c.ID, "parent_id": c.ParentID, "author": c.AuthorName,
			"content": c.Content, "created_at": c.CreatedAt,
		})
	}
	return mcpJSON(out), nil
}
