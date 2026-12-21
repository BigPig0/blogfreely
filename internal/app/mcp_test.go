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

	// member owns no blog
	text, isErr := mcpTool(t, site, memberToken, "list_blogs", map[string]any{})
	if isErr || strings.TrimSpace(text) != "[]" {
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

func TestMCPCommentIdentitySelection(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	adminToken := apiTokenFor(t, site, admin.ID, "identity-agent")
	blogs, err := site.store.BlogsByOwner(admin.ID)
	if err != nil || len(blogs) == 0 {
		t.Fatal(err)
	}
	first := blogs[0]
	second := site.createBlog(t, admin.ID, "second", "Second Blog", "")

	text, isErr := mcpTool(t, site, adminToken, "create_post", map[string]any{
		"blog": first.Alias, "title": "MCP identity", "content": "body",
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
	text, isErr = mcpTool(t, site, adminToken, "create_comment", map[string]any{
		"blog": first.Alias, "slug": created.Slug, "content": "as second", "as": second.Alias,
	})
	if isErr {
		t.Fatalf("create_comment as second failed: %s", text)
	}
	text, isErr = mcpTool(t, site, adminToken, "create_comment", map[string]any{
		"blog": first.Alias, "slug": created.Slug, "content": "as default",
	})
	if isErr {
		t.Fatalf("create_comment default failed: %s", text)
	}

	other := site.createMember(t, "other", "other-password")
	site.createBlog(t, other.ID, "other-blog", "Other Blog", "")
	text, isErr = mcpTool(t, site, adminToken, "create_comment", map[string]any{
		"blog": first.Alias, "slug": created.Slug, "content": "forged", "as": "other-blog",
	})
	if !isErr || !strings.Contains(text, "does not belong") {
		t.Fatalf("foreign identity comment = %q (err=%v)", text, isErr)
	}

	text, isErr = mcpTool(t, site, adminToken, "list_comments", map[string]any{
		"blog": first.Alias, "slug": created.Slug,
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
	byContent := map[string]string{}
	for _, c := range comments {
		byContent[strings.TrimSpace(c.Content)] = c.Author
	}
	if len(byContent) != 2 || byContent["<p>as second</p>"] != second.Title ||
		byContent["<p>as default</p>"] != first.Title {
		t.Fatalf("comment authors = %v (other account %q)", byContent, other.Name())
	}
}
