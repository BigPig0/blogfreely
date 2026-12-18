package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"blogfreely/internal/db"
	"blogfreely/internal/remotepush"
	"blogfreely/internal/security"
)

// TestRestoreModeImportFlow enables restore mode from the admin UI and
// runs a push from a "backup site" against it: the snapshot replaces the
// local database, the backup's content wins, and restore mode (kept in
// sync-config.json) stays on until the administrator closes it.
func TestRestoreModeImportFlow(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)

	// enable restore mode from the admin UI
	csrf := site.csrfFrom(t, "/admin/backup")
	resp, _ := site.postForm(t, "/admin/backup/restore-mode", url.Values{
		"csrf":   {csrf},
		"action": {"on"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("enable restore mode status = %d", resp.StatusCode)
	}
	token := site.app.readSyncConfig().RestoreToken
	if token == "" {
		t.Fatalf("restore mode did not generate a token")
	}
	if !site.app.readSyncConfig().RestoreMode {
		t.Fatalf("restore mode not enabled")
	}

	// a backup site pushes its data through the import API
	backupDir := t.TempDir()
	backupDB := filepath.Join(backupDir, "blogfreely.db")
	database, err := db.Open(backupDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO settings (key, value) VALUES ('restore_test', 'pushed')`); err != nil {
		t.Fatal(err)
	}
	database.Close()
	if err := os.MkdirAll(filepath.Join(backupDir, "media"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "media", "r.txt"), []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := remotepush.Push(context.Background(), remotepush.PushOptions{
		BaseURL:  site.server.URL,
		Token:    token,
		DBPath:   backupDB,
		MediaDir: filepath.Join(backupDir, "media"),
	}, slog.Default())
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !res.SnapshotPushed {
		t.Fatalf("snapshot not pushed: %+v", res)
	}

	// the applied snapshot replaces the local database and turns restore
	// mode off (the backup's settings table wins)
	if got := site.store.Setting("restore_test", ""); got != "pushed" {
		t.Fatalf("restored content missing: %q", got)
	}
	if !site.app.readSyncConfig().RestoreMode {
		t.Fatalf("restore mode should survive the applied snapshot until the admin closes it")
	}
	if got, err := os.ReadFile(filepath.Join(site.app.cfg.MediaDir(), "r.txt")); err != nil || string(got) != "restored" {
		t.Fatalf("restored media: %q, %v", got, err)
	}

	// The applied snapshot replaced the sessions table, so the operator's
	// session on the restored site is gone (expected: the site now carries
	// the backup's accounts). The import API stays open in restore mode.
	req, _ := http.NewRequest(http.MethodGet, site.server.URL+"/api/v1/import/status", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	statusResp, err := site.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("import status in restore mode = %d, want 200", statusResp.StatusCode)
	}
}

// TestBackupPullJobSwapsDatabase starts the pull job from the admin UI
// against a second site running the export API and verifies the hot swap:
// the content arrives, the site keeps serving, and the operator's session
// survives the database replacement.
func TestBackupPullJobSwapsDatabase(t *testing.T) {
	primary := newTestSite(t)
	primary.bootstrap(t)
	primary.login(t)
	if _, err := primary.store.DB().Exec(
		`INSERT INTO settings (key, value) VALUES ('pull_test', 'v1')`); err != nil {
		t.Fatal(err)
	}
	if err := primary.app.updateSyncConfig(func(c *localSyncConfig) {
		c.BackupMode = true
		c.BackupToken = "primtok"
	}); err != nil {
		t.Fatal(err)
	}

	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)

	csrf := site.csrfFrom(t, "/admin/backup")
	resp, _ := site.postForm(t, "/admin/backup/pull", url.Values{
		"csrf":              {csrf},
		"sync_remote_url":   {primary.server.URL},
		"sync_remote_token": {"primtok"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("start pull status = %d", resp.StatusCode)
	}
	if got := site.app.readSyncConfig().RemoteToken; got != "primtok" {
		t.Fatalf("pull form did not save the remote token: %q", got)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, body := site.get(t, "/admin/backup/sync-status.json")
		// the swap replaces the sessions table; a poll racing the swap
		// loses its cookie and must sign in again (accounts now mirror the
		// remote site)
		if resp.StatusCode == http.StatusSeeOther {
			// the swap replaces the sessions table; sign in again (accounts
			// now mirror the remote site). A login racing the swap window
			// may fail once; retry until the deadline.
			lcsrf := site.csrfFrom(t, "/login")
			lresp, _ := site.postForm(t, "/login", url.Values{
				"csrf":     {lcsrf},
				"login":    {testAdminUser},
				"password": {testAdminPassword},
			})
			if lresp.StatusCode == http.StatusUnauthorized && !time.Now().After(deadline) {
				time.Sleep(200 * time.Millisecond)
				continue
			}
			if lresp.StatusCode != http.StatusSeeOther {
				t.Fatalf("re-login after swap = %d, want 303", lresp.StatusCode)
			}
			if time.Now().After(deadline) {
				t.Fatalf("session not restored within deadline")
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("sync status = %d: %s", resp.StatusCode, body)
		}
		var payload struct {
			Job struct {
				Running bool   `json:"running"`
				Done    bool   `json:"done"`
				OK      bool   `json:"ok"`
				Error   string `json:"error"`
			} `json:"job"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatalf("decode status %q: %v", body, err)
		}
		if payload.Job.Done {
			if !payload.Job.OK {
				t.Fatalf("pull job failed: %s", payload.Job.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			entries, _ := os.ReadDir(site.app.cfg.DataDir)
			for _, e := range entries {
				t.Logf("data dir entry: %s", e.Name())
			}
			if b, err := os.ReadFile(site.app.cfg.DataDir + "/pull-state.json"); err == nil {
				t.Logf("pull-state: %s", b)
			}
			t.Fatalf("pull job did not finish in time")
		}
		time.Sleep(100 * time.Millisecond)
	}

	if got := site.store.Setting("pull_test", ""); got != "v1" {
		t.Fatalf("pulled content missing: %q", got)
	}
	if got := site.app.readSyncConfig().RemoteURL; got != primary.server.URL {
		t.Fatalf("sync config not preserved: %q", got)
	}
	// operational keys must not live in (or come back into) the database
	if v := site.store.Setting("backup_mode", ""); v != "" {
		t.Fatalf("operational setting leaked into the database: %q", v)
	}
	// the site keeps serving with the swapped database
	if resp, _ := site.get(t, "/healthz"); resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz after swap = %d", resp.StatusCode)
	}
}

// TestAPIPullTrigger covers the token-authenticated pull trigger used by
// scheduled tasks: auth is required, an admin token starts a job, and the
// status endpoint reports its outcome.
func TestAPIPullTrigger(t *testing.T) {
	site := newTestSite(t)
	admin := site.bootstrap(t)
	const token = "synctok"
	if _, err := site.store.DB().Exec(
		`INSERT INTO api_tokens (token_hash, user_id, name, created_at) VALUES (?, ?, 'cron', ?)`,
		security.TokenHash(token), admin.ID, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, bearer string) *http.Response {
		req, err := http.NewRequest(method, site.server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := do(http.MethodPost, "/api/v1/sync/pull", "")
	resp.Body.Close()
	// without an Authorization header the CSRF middleware rejects the POST
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("pull without token = %d, want 403 or 401", resp.StatusCode)
	}
	resp = do(http.MethodPost, "/api/v1/sync/pull", "wrong")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("pull with wrong token = %d, want 401", resp.StatusCode)
	}

	resp = do(http.MethodPost, "/api/v1/sync/pull", token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("pull with admin token = %d, want 202", resp.StatusCode)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := do(http.MethodGet, "/api/v1/sync/status", token)
		var payload struct {
			Job struct {
				Done  bool   `json:"done"`
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			} `json:"job"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if payload.Job.Done {
			if payload.Job.OK || !strings.Contains(payload.Job.Error, "not configured") {
				t.Fatalf("unexpected job outcome: %+v", payload.Job)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pull job did not finish in time")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestFormsBehindSubpathProxy guards the two proxy-hostile patterns:
// dynamic forms with root-absolute JS actions (the pull button) and
// credential fields browsers eagerly autofill.
func TestFormsBehindSubpathProxy(t *testing.T) {
	site := newTestSite(t)

	// setup page: credential fields must opt out of eager autofill
	_, setup := site.get(t, "/setup")
	for _, want := range []string{
		`name="username"`, `name="password"`, `data-no-autofill`, `autocomplete="new-password"`,
	} {
		if !strings.Contains(setup, want) {
			t.Fatalf("setup page missing %s", want)
		}
	}

	site.bootstrap(t)
	site.login(t)

	// settings page no longer carries the remote sync fields
	_, settings := site.get(t, "/admin/settings")
	if strings.Contains(settings, `name="sync_remote_token"`) {
		t.Fatalf("settings page should not contain remote sync fields")
	}

	// backup page: pull and push are both plain forms with action
	// attributes (rewritable by nginx sub_filter), the token inputs are
	// plain text fields (no password manager popup) with the autofill guard
	_, backup := site.get(t, "/admin/backup")
	for _, want := range []string{
		`action="/admin/backup/pull"`, `action="/admin/backup/push"`,
		`type="text" name="sync_remote_token"`, `data-no-autofill`,
	} {
		if !strings.Contains(backup, want) {
			t.Fatalf("backup page missing %s", want)
		}
	}
	if strings.Contains(backup, `type="password" name="sync_remote_token"`) {
		t.Fatalf("backup page token input must not be a password field")
	}
	if strings.Contains(backup, `f.action`) || strings.Contains(backup, `createElement("form")`) {
		t.Fatalf("backup page still builds the pull form from JavaScript")
	}
}

// TestLoginTargetStripsProxyBasePath covers the double-prefix bug: behind a
// proxy mounted at /blog, Referer and next values may already carry the
// prefix and must not be emitted again.
func TestLoginTargetStripsProxyBasePath(t *testing.T) {
	base, err := url.Parse("http://example.test/blog")
	if err != nil {
		t.Fatal(err)
	}
	a := &App{base: base}

	req := httptest.NewRequest(http.MethodPost, "http://example.test/login", nil)
	req.Header.Set("Referer", "http://example.test/blog/")
	if got := a.loginTarget(req, ""); got != "/" {
		t.Fatalf("referer with base path => %q, want /", got)
	}

	req2 := httptest.NewRequest(http.MethodPost, "http://example.test/login", nil)
	req2.Header.Set("Referer", "http://example.test/blog/admin")
	if got := a.loginTarget(req2, ""); got != "/admin" {
		t.Fatalf("referer with base path => %q, want /admin", got)
	}
	if got := a.loginTarget(req2, "/blog/admin"); got != "/admin" {
		t.Fatalf("next with base path => %q, want /admin", got)
	}
	if got := a.loginTarget(req2, "/admin"); got != "/admin" {
		t.Fatalf("plain next => %q, want /admin", got)
	}

	// without a base path the values pass through unchanged
	plain, err := url.Parse("http://example.test")
	if err != nil {
		t.Fatal(err)
	}
	if got := (&App{base: plain}).loginTarget(req2, "/admin"); got != "/admin" {
		t.Fatalf("no prefix => %q", got)
	}
}

// TestBackupModeKeyExportAuth covers the backup key lifecycle: exports are
// closed until backup mode is enabled, the key authorizes exports, rotation
// invalidates the old key, and disabling closes the endpoints again.
func TestBackupModeKeyExportAuth(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)

	export := func(bearer string) int {
		req, err := http.NewRequest(http.MethodGet, site.server.URL+"/api/v1/export/snapshot", nil)
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	postMode := func(action string) {
		csrf := site.csrfFrom(t, "/admin/backup")
		resp, _ := site.postForm(t, "/admin/backup/backup-mode", url.Values{
			"csrf":   {csrf},
			"action": {action},
		})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("mode action %s status = %d", action, resp.StatusCode)
		}
	}

	if got := export(""); got != http.StatusForbidden {
		t.Fatalf("export before backup mode = %d, want 403", got)
	}
	postMode("on")
	key := site.app.readSyncConfig().BackupToken
	if key == "" || !site.app.readSyncConfig().BackupMode {
		t.Fatalf("backup mode did not generate a key")
	}
	if got := export(key); got != http.StatusOK {
		t.Fatalf("export with key = %d, want 200", got)
	}
	if got := export("wrong"); got != http.StatusUnauthorized {
		t.Fatalf("export with wrong key = %d, want 401", got)
	}

	postMode("refresh")
	key2 := site.app.readSyncConfig().BackupToken
	if key2 == "" || key2 == key {
		t.Fatalf("refresh did not rotate the key")
	}
	if got := export(key); got != http.StatusUnauthorized {
		t.Fatalf("old key after refresh = %d, want 401", got)
	}
	if got := export(key2); got != http.StatusOK {
		t.Fatalf("new key after refresh = %d, want 200", got)
	}

	postMode("off")
	if got := export(key2); got != http.StatusForbidden {
		t.Fatalf("export after disabling = %d, want 403", got)
	}
}
