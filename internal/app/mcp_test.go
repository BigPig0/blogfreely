package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"blogfreely/internal/security"
)

// apiTokenFor inserts an API token for the user and returns its plaintext.
func apiTokenFor(t *testing.T, site *testSite, userID int64, name string) string {
	t.Helper()
	token := "mcp-test-" + name + "-token"
	if _, err := site.store.DB().Exec(
		`INSERT INTO api_tokens (token_hash, user_id, name, created_at) VALUES (?, ?, ?, ?)`,
		security.TokenHash(token), userID, name, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	return token
}

func mcpRequest(t *testing.T, site *testSite, token string, payload any) (int, map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, site.server.URL+"/mcp", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}
	}
	return resp.StatusCode, out
}

// mcpTool invokes a tool and returns the text and isError flag; schema-level
// failures (JSON-RPC errors) fail the test immediately.
func mcpTool(t *testing.T, site *testSite, token, name string, args map[string]any) (string, bool) {
	t.Helper()
	status, out := mcpRequest(t, site, token, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call %s status = %d: %v", name, status, out)
	}
	if e, ok := out["error"]; ok {
		t.Fatalf("tools/call %s rpc error: %v", name, e)
	}
	result, _ := out["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("tools/call %s returned no content: %v", name, out)
	}
	item, _ := content[0].(map[string]any)
	text, _ := item["text"].(string)
	isErr, _ := result["isError"].(bool)
	return text, isErr
}

func TestMCPProtocolAndTools(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	token := apiTokenFor(t, site, admin.ID, "agent")

	// authentication is required
	status, _ := mcpRequest(t, site, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("initialize without token = %d, want 401", status)
	}

	// initialize handshake
	status, out := mcpRequest(t, site, token, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "test", "version": "1"}},
	})
	if status != http.StatusOK {
		t.Fatalf("initialize status = %d: %v", status, out)
	}
	result, _ := out["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	if info, _ := result["serverInfo"].(map[string]any); info["name"] != "blogfreely" {
		t.Fatalf("serverInfo = %v", result["serverInfo"])
	}
	if _, ok := result["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatalf("capabilities missing tools: %v", result["capabilities"])
	}

	// notifications get 202 with no body
	if status, _ := mcpRequest(t, site, token, map[string]any{
		"jsonrpc": "2.0", "method": "notifications/initialized",
	}); status != http.StatusAccepted {
		t.Fatalf("initialized notification status = %d, want 202", status)
	}

	// tools/list
	_, out = mcpRequest(t, site, token, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	list, _ := out["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, item := range list {
		names[item.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{
		"list_blogs", "list_posts", "get_post", "create_post", "update_post",
		"delete_post", "create_comment", "list_comments",
	} {
		if !names[want] {
			t.Fatalf("tools/list missing %s: %v", want, names)
		}
	}

	// list_blogs finds the bootstrap blog
	text, isErr := mcpTool(t, site, token, "list_blogs", map[string]any{})
	if isErr {
		t.Fatalf("list_blogs failed: %s", text)
	}
	var blogs []struct {
		Alias string `json:"alias"`
	}
	if err := json.Unmarshal([]byte(text), &blogs); err != nil || len(blogs) == 0 {
		t.Fatalf("list_blogs result %q: %v", text, err)
	}
	alias := blogs[0].Alias

	// create_post (single blog: alias may be omitted)
	text, isErr = mcpTool(t, site, token, "create_post", map[string]any{
		"title": "Hello MCP", "content": "# Hi\n\nwritten by an agent", "tags": []string{"mcp"},
	})
	if isErr {
		t.Fatalf("create_post failed: %s", text)
	}
	var created struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal([]byte(text), &created); err != nil || created.ID == 0 {
		t.Fatalf("create_post result %q: %v", text, err)
	}
	parts := strings.Split(strings.Trim(created.URL, "/"), "/")
	if len(parts) != 5 || parts[0] != alias || len(parts[1]) != 4 || len(parts[2]) != 2 ||
		len(parts[3]) != 2 || parts[4] != strconv.FormatInt(created.ID, 10) {
		t.Fatalf("unexpected post url %q", created.URL)
	}
	// the post is publicly visible
	if resp, body := site.get(t, created.URL); resp.StatusCode != 200 || !strings.Contains(body, "Hello MCP") {
		t.Fatalf("post page = %d", resp.StatusCode)
	}

	// get_post + update_post
	text, isErr = mcpTool(t, site, token, "get_post", map[string]any{"id": created.ID})
	if isErr || !strings.Contains(text, "written by an agent") {
		t.Fatalf("get_post failed: %s", text)
	}
	text, isErr = mcpTool(t, site, token, "update_post", map[string]any{"id": created.ID, "title": "Hello MCP 2"})
	if isErr || !strings.Contains(text, "Hello MCP 2") {
		t.Fatalf("update_post failed: %s", text)
	}
	if _, body := site.get(t, created.URL); !strings.Contains(body, "Hello MCP 2") {
		t.Fatalf("updated title not visible on the post page")
	}

	// create_comment as the post author (approved immediately) + list_comments
	text, isErr = mcpTool(t, site, token, "create_comment", map[string]any{
		"blog": alias, "slug": created.Slug, "content": "first!",
	})
	if isErr || !strings.Contains(text, `"status": "approved"`) {
		t.Fatalf("create_comment failed: %s", text)
	}
	text, isErr = mcpTool(t, site, token, "list_comments", map[string]any{"blog": alias, "slug": created.Slug})
	if isErr || !strings.Contains(text, "first!") {
		t.Fatalf("list_comments failed: %s", text)
	}

	// list_posts includes the new post
	text, isErr = mcpTool(t, site, token, "list_posts", map[string]any{"blog": alias})
	if isErr || !strings.Contains(text, created.Slug) {
		t.Fatalf("list_posts failed: %s", text)
	}

	// delete_post
	text, isErr = mcpTool(t, site, token, "delete_post", map[string]any{"id": created.ID})
	if isErr || !strings.Contains(text, "deleted") {
		t.Fatalf("delete_post failed: %s", text)
	}
	if text, isErr = mcpTool(t, site, token, "get_post", map[string]any{"id": created.ID}); !isErr {
		t.Fatalf("deleted post still reachable: %s", text)
	}

	// unknown tool is a JSON-RPC error
	_, out = mcpRequest(t, site, token, map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": "no_such_tool", "arguments": map[string]any{}},
	})
	if out["error"] == nil {
		t.Fatalf("unknown tool did not return a JSON-RPC error: %v", out)
	}
}

func TestMCPMemberPermissions(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	adminToken := apiTokenFor(t, site, admin.ID, "admin-agent")
	member := site.createMember(t, "writer", "writer-password")
	memberToken := apiTokenFor(t, site, member.ID, "member-agent")

	// every account is its own single profile/blog
	text, isErr := mcpTool(t, site, memberToken, "list_blogs", map[string]any{})
	if isErr || !strings.Contains(text, `"alias": "writer"`) {
		t.Fatalf("member list_blogs = %q (err=%v)", text, isErr)
	}

	// admin creates a published post
	text, isErr = mcpTool(t, site, adminToken, "create_post", map[string]any{
		"title": "Admin post", "content": "body",
	})
	if isErr {
		t.Fatalf("admin create_post failed: %s", text)
	}
	var created struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal([]byte(text), &created); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	parts := strings.Split(strings.Trim(created.URL, "/"), "/")
	if len(parts) != 5 {
		t.Fatalf("unexpected post url %q", created.URL)
	}
	alias, slug := parts[0], created.Slug

	// member cannot publish to the admin's blog or read/edit the admin's post
	if text, isErr := mcpTool(t, site, memberToken, "create_post", map[string]any{
		"blog": alias, "title": "x", "content": "y",
	}); !isErr || !strings.Contains(text, "forbidden") {
		t.Fatalf("member create_post on foreign blog = %q (err=%v)", text, isErr)
	}
	if text, isErr := mcpTool(t, site, memberToken, "get_post", map[string]any{"id": created.ID}); !isErr {
		t.Fatalf("member get_post on foreign post = %q", text)
	}

	// member comments are held for moderation (pending), not listed as approved
	text, isErr = mcpTool(t, site, memberToken, "create_comment", map[string]any{
		"blog": alias, "slug": slug, "content": "member comment",
	})
	if isErr || !strings.Contains(text, `"status": "pending"`) {
		t.Fatalf("member create_comment = %q (err=%v)", text, isErr)
	}
	if text, isErr := mcpTool(t, site, memberToken, "list_comments", map[string]any{
		"blog": alias, "slug": slug,
	}); isErr || strings.Contains(text, "member comment") {
		t.Fatalf("pending comment leaked into approved list: %q", text)
	}
}

func TestMCPCreateUserAdminOnly(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	admin, err := site.store.AdminByUsername(testAdminUser)
	if err != nil {
		t.Fatal(err)
	}
	adminToken := "admin-mcp-token"
	if err := site.store.CreateAdminToken(admin.ID, "admin-agent", security.TokenHash(adminToken), adminToken); err != nil {
		t.Fatal(err)
	}
	member := site.createMember(t, "writer", "writer-password")
	memberToken := apiTokenFor(t, site, member.ID, "member-create-user")

	toolsList := func(token string) map[string]bool {
		t.Helper()
		status, out := mcpRequest(t, site, token, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/list",
		})
		if status != http.StatusOK {
			t.Fatalf("tools/list status = %d: %v", status, out)
		}
		names := map[string]bool{}
		for _, item := range out["result"].(map[string]any)["tools"].([]any) {
			names[item.(map[string]any)["name"].(string)] = true
		}
		return names
	}
	if !toolsList(adminToken)["create_user"] {
		t.Fatal("admin tools/list missing create_user")
	}
	if toolsList(memberToken)["create_user"] {
		t.Fatal("member tools/list must not include create_user")
	}

	// A normal member cannot call the admin tool directly either.
	status, out := mcpRequest(t, site, memberToken, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "create_user", "arguments": map[string]any{
			"username": "sneak", "email": "sneak@example.com", "password": "password123",
			"blog_title": "Sneak",
		}},
	})
	if status != http.StatusOK || out["error"] == nil {
		t.Fatalf("member create_user call = %d %v, want JSON-RPC error", status, out)
	}

	// Admin creates a member with a named blog in one call.
	text, isErr := mcpTool(t, site, adminToken, "create_user", map[string]any{
		"username": "breeze", "email": "breeze@example.com", "password": "breeze-pass-123",
		"display_name": "江上清风", "description": "取之无禁，用之不竭。", "language": "zh-CN",
	})
	if isErr {
		t.Fatalf("create_user failed: %s", text)
	}
	var created struct {
		ID          int64  `json:"id"`
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Blog        struct {
			Alias       string `json:"alias"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"blog"`
	}
	if err := json.Unmarshal([]byte(text), &created); err != nil {
		t.Fatalf("decode create_user result %q: %v", text, err)
	}
	if created.ID == 0 || created.Username != "breeze" || created.DisplayName != "江上清风" ||
		created.Blog.Alias != "breeze" || created.Blog.Title != "江上清风" ||
		created.Blog.Description != "取之无禁，用之不竭。" {
		t.Fatalf("unexpected create_user result: %+v", created)
	}
	u, err := site.store.UserByUsername("breeze")
	if err != nil {
		t.Fatal(err)
	}
	if u.Role != "author" || !u.CreatedByAdmin || !u.EmailVerified || u.Language != "zh-CN" {
		t.Fatalf("new user flags = %+v", u)
	}
	if !security.VerifyPassword(u.PasswordHash, "breeze-pass-123") {
		t.Fatal("password does not verify")
	}
	blog, err := site.store.BlogByAlias("breeze")
	if err != nil {
		t.Fatal(err)
	}
	if blog.ID != u.ID || blog.Name() != "江上清风" || blog.Language != "zh-CN" {
		t.Fatalf("new blog = %+v", blog)
	}
	if resp, body := site.get(t, "/breeze/"); resp.StatusCode != 200 || !strings.Contains(body, "江上清风") {
		t.Fatalf("new blog page = %d", resp.StatusCode)
	}

	// Duplicate account/alias is rejected cleanly and a new member still
	// cannot see admin tools.
	text, isErr = mcpTool(t, site, adminToken, "create_user", map[string]any{
		"username": "breeze", "email": "other@example.com", "password": "password123",
		"display_name": "Other",
	})
	if !isErr || !strings.Contains(text, "already taken") {
		t.Fatalf("duplicate create_user = %q (err=%v)", text, isErr)
	}
	if toolsList(apiTokenFor(t, site, u.ID, "breeze-agent"))["create_user"] {
		t.Fatal("new member must not see create_user")
	}
}

func TestMCPCommentsUseNickname(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	adminToken := apiTokenFor(t, site, admin.ID, "nickname-agent")
	if err := site.store.UpdateUserProfile(admin.ID, "老编", admin.Email, "zh-CN"); err != nil {
		t.Fatal(err)
	}
	blogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	blog := blogs[0]

	text, isErr := mcpTool(t, site, adminToken, "create_post", map[string]any{
		"blog": blog.Username, "title": "MCP nickname", "content": "body",
	})
	if isErr {
		t.Fatalf("create_post failed: %s", text)
	}
	var created struct {
		Slug string `json:"slug"`
	}
	if err := json.Unmarshal([]byte(text), &created); err != nil {
		t.Fatal(err)
	}
	// extra "as" arguments are ignored: comments always use the nickname
	text, isErr = mcpTool(t, site, adminToken, "create_comment", map[string]any{
		"blog": blog.Username, "slug": created.Slug, "content": "hello", "as": "whatever",
	})
	if isErr {
		t.Fatalf("create_comment failed: %s", text)
	}
	text, isErr = mcpTool(t, site, adminToken, "list_comments", map[string]any{
		"blog": blog.Username, "slug": created.Slug,
	})
	if isErr {
		t.Fatalf("list_comments failed: %s", text)
	}
	var comments []struct {
		Author  string `json:"author"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(text), &comments); err != nil {
		t.Fatalf("decode comments %q: %v", text, err)
	}
	if len(comments) != 1 || comments[0].Author != "老编" {
		t.Fatalf("comment authors = %+v, want nickname 老编", comments)
	}
}
