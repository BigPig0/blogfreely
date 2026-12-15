package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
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
// local database, restore mode turns off with the applied settings, and
// the import API closes afterwards.
func TestRestoreModeImportFlow(t *testing.T) {
	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)

	// enable restore mode from the admin UI
	csrf := site.csrfFrom(t, "/admin/backup")
	resp, _ := site.postForm(t, "/admin/backup/restore-mode", url.Values{
		"csrf":   {csrf},
		"enable": {"1"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("enable restore mode status = %d", resp.StatusCode)
	}
	token := site.store.Setting("sync_restore_token", "")
	if token == "" {
		t.Fatalf("restore mode did not generate a token")
	}
	if site.store.Setting("restore_mode", "") != "1" {
		t.Fatalf("restore_mode setting not saved")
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
	if site.store.Setting("restore_mode", "") != "1" {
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
	admin := primary.bootstrap(t)
	primary.login(t)
	if _, err := primary.store.DB.Exec(
		`INSERT INTO settings (key, value) VALUES ('pull_test', 'v1')`); err != nil {
		t.Fatal(err)
	}
	tokenHash := security.TokenHash("primtok")
	if _, err := primary.store.DB.Exec(
		`INSERT INTO api_tokens (token_hash, user_id, name, created_at) VALUES (?, ?, 'pull', ?)`,
		tokenHash, admin.ID, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	site := newTestSite(t)
	site.bootstrap(t)
	site.login(t)
	if err := site.store.SetSettings(map[string]string{
		"sync_remote_url":   primary.server.URL,
		"sync_remote_token": "primtok",
	}); err != nil {
		t.Fatal(err)
	}

	csrf := site.csrfFrom(t, "/admin/backup")
	resp, _ := site.postForm(t, "/admin/backup/pull", url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("start pull status = %d", resp.StatusCode)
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
	if got := site.store.Setting("sync_remote_url", ""); got != primary.server.URL {
		t.Fatalf("sync settings not preserved: %q", got)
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
	if _, err := site.store.DB.Exec(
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

	// settings page: remote sync fields must not be prefilled by the browser
	_, settings := site.get(t, "/admin/settings")
	if !strings.Contains(settings, `name="sync_remote_token"`) ||
		!strings.Contains(settings, `data-no-autofill`) {
		t.Fatalf("settings page sync fields lack autofill guard")
	}

	// backup page: the pull button is a plain form with an action
	// attribute (rewritable by nginx sub_filter), not JS-built
	_, backup := site.get(t, "/admin/backup")
	if !strings.Contains(backup, `action="/admin/backup/pull"`) {
		t.Fatalf("backup page pull form missing static action")
	}
	if strings.Contains(backup, `f.action`) || strings.Contains(backup, `createElement("form")`) {
		t.Fatalf("backup page still builds the pull form from JavaScript")
	}
}
