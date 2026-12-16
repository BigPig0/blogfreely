package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"blogfreely/internal/db"
	"blogfreely/internal/model"
	"blogfreely/internal/remotepull"
	"blogfreely/internal/remotepush"
	"blogfreely/internal/security"
)

// The backup/restore UI lives on /admin/backup. From there an
// administrator can:
//
//   - pull the daily copy from the remote site ("拉取备份"), which swaps
//     the local database in process — no CLI needed;
//   - push this site's data to a (re)deployed remote ("还原"), for the
//     disaster case where the backup site is the only copy left;
//   - turn on restore mode, which opens the import API so the backup
//     site may push into this site.
//
// All of it runs against the admin export/import API; transfers are
// incremental and resumable.

// startSyncJob launches fn unless a job is already running. It reports
// whether the job was started.
func (a *App) startSyncJob(kind string, fn func(context.Context)) bool {
	a.jobMu.Lock()
	if a.syncJob.Running {
		a.jobMu.Unlock()
		return false
	}
	a.syncJob = SyncJob{Running: true, Kind: kind, Started: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	a.jobMu.Unlock()

	go func() {
		defer cancel()
		fn(ctx)
		a.jobMu.Lock()
		a.syncJob.Running = false
		a.syncJob.Done = true
		a.syncJob.Finished = time.Now()
		a.jobMu.Unlock()
	}()
	return true
}

// finishSyncJob records the outcome of the current job and logs it so
// failures are visible in the service journal.
func (a *App) finishSyncJob(ok bool, summary, errMsg string) {
	a.jobMu.Lock()
	a.syncJob.OK = ok
	a.syncJob.Summary = summary
	a.syncJob.Error = errMsg
	kind := a.syncJob.Kind
	a.jobMu.Unlock()
	if ok {
		a.log.Info("sync job finished", "kind", kind, "summary", summary)
	} else {
		a.log.Warn("sync job failed", "kind", kind, "err", errMsg)
	}
}

// syncRemote reads the pull/push target from the local sync config file.
func (a *App) syncRemote() (url, token string) {
	cfg := a.readSyncConfig()
	return cfg.RemoteURL, cfg.RemoteToken
}

// adminSyncPull starts a pull job from the admin page button. The current
// admin session is carried into the applied snapshot (mapped by username),
// so the operator is not logged out by the swap.
func (a *App) adminSyncPull(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	// The pull form carries the same remote url + token pair as the push
	// form: the url replaces the stored one, a blank token keeps it.
	url := strings.TrimSpace(r.FormValue("sync_remote_url"))
	token := strings.TrimSpace(r.FormValue("sync_remote_token"))
	if url != "" || token != "" {
		if err := a.updateSyncConfig(func(c *localSyncConfig) {
			if url != "" {
				c.RemoteURL = url
			}
			if token != "" {
				c.RemoteToken = token
			}
		}); err != nil {
			http.Redirect(w, r, "/admin/backup?err=error.server", http.StatusSeeOther)
			return
		}
	}
	if cfg := a.readSyncConfig(); strings.TrimSpace(cfg.RemoteURL) == "" || strings.TrimSpace(cfg.RemoteToken) == "" {
		http.Redirect(w, r, "/admin/backup?err=admin.sync_missing_target", http.StatusSeeOther)
		return
	}
	var keep *model.Session
	var keepUsername string
	if sess := currentSession(r); sess != nil && sess.TokenHash != "" {
		if s, ok := a.captureSession(sess.TokenHash); ok {
			keep = &s
			_ = a.store.DB.QueryRow(`SELECT username FROM users WHERE id = ?`,
				s.UserID).Scan(&keepUsername)
		}
	}
	if !a.startPullJob(keep, keepUsername) {
		http.Redirect(w, r, "/admin/backup?err=admin.sync_already_running", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/backup?ok=admin.sync_started", http.StatusSeeOther)
}

// startPullJob launches the pull job: fetch the remote snapshot and media
// and swap them into the local data directory in process. keep, when set,
// is the admin session to write into the applied snapshot.
func (a *App) startPullJob(keep *model.Session, keepUsername string) bool {
	return a.startSyncJob("pull", func(ctx context.Context) {
		url, token := a.syncRemote()
		o := remotepull.Options{
			BaseURL:  url,
			Token:    token,
			DataDir:  a.cfg.DataDir,
			DBPath:   a.cfg.DBPath,
			MediaDir: a.cfg.MediaDir(),
		}
		sha, size, media, err := remotepull.Fetch(ctx, o, a.log)
		if err != nil {
			a.recordSync("拉取", "失败："+err.Error())
			a.finishSyncJob(false, "", err.Error())
			return
		}
		if remotepull.AppliedSHA(a.cfg.DataDir) == sha {
			msg := fmt.Sprintf("数据已是最新（%d 字节，媒体 %d 个文件已增量更新）", size, media)
			a.recordSync("拉取", msg)
			a.finishSyncJob(true, msg, "")
			return
		}
		// The applied snapshot replaces the sessions table, which would
		// log the operator out. Write the current session into the staged
		// snapshot (mapped to the same username) before the swap, so the
		// browser session survives it.
		if keep != nil {
			staged := filepath.Join(filepath.Dir(a.cfg.DBPath), "pull-snapshot.part")
			if err := insertSessionIntoSnapshot(staged, *keep, keepUsername); err != nil {
				a.log.Warn("could not carry session into snapshot", "err", err)
			}
		}
		if err := a.hotSwapSnapshot(o, sha); err != nil {
			a.recordSync("拉取", "失败："+err.Error())
			a.finishSyncJob(false, "", err.Error())
			return
		}
		msg := fmt.Sprintf("已应用远端快照（%d 字节，媒体 %d 个文件已增量更新）", size, media)
		a.recordSync("拉取", msg)
		a.finishSyncJob(true, msg, "")
	})
}

// apiSyncPull answers POST /api/v1/sync/pull: an administrator API token
// starts the same pull job as the admin page button, so scheduled tasks do
// not need a browser session.
// authorizedSyncTrigger allows the pull trigger for an administrator API
// token or for the remote sync key stored in the settings (the backup key),
// so scheduled tasks work on a fresh replica before any local token exists.
func (a *App) authorizedSyncTrigger(r *http.Request) bool {
	if u := a.apiUser(r); u != nil && u.IsAdmin() {
		return true
	}
	key := a.readSyncConfig().RemoteToken
	if key == "" {
		return false
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(key)) == 1
}

func (a *App) apiSyncPull(w http.ResponseWriter, r *http.Request) {
	if !a.authorizedSyncTrigger(r) {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	if !a.startPullJob(nil, "") {
		writeJSON(w, 409, map[string]string{"error": "a sync job is already running"})
		return
	}
	writeJSON(w, 202, map[string]any{"started": true})
}

// apiSyncStatus answers GET /api/v1/sync/status with the current job state.
func (a *App) apiSyncStatus(w http.ResponseWriter, r *http.Request) {
	if !a.authorizedSyncTrigger(r) {
		writeJSON(w, 401, map[string]string{"error": "authentication required"})
		return
	}
	a.jobMu.Lock()
	job := a.syncJob
	a.jobMu.Unlock()
	writeJSON(w, 200, map[string]any{"job": job})
}

// captureSession loads a full session row so it can survive a snapshot
// swap.
func (a *App) captureSession(tokenHash string) (model.Session, bool) {
	var s model.Session
	err := a.store.DB.QueryRow(`SELECT token_hash, user_id, csrf_token, ip, user_agent, created_at, expires_at
		FROM sessions WHERE token_hash = ?`, tokenHash).Scan(
		&s.TokenHash, &s.UserID, &s.CSRFToken, &s.IP, &s.UserAgent, &s.CreatedAt, &s.ExpiresAt)
	return s, err == nil
}

// insertSessionIntoSnapshot writes a session row into the staged snapshot,
// mapping it to the same username in the snapshot's users table so the
// operator stays signed in across the swap.
func insertSessionIntoSnapshot(snapshotPath string, s model.Session, username string) error {
	database, err := db.Open(snapshotPath) // idempotent migrations
	if err != nil {
		return err
	}
	defer database.Close()
	_, err = database.Exec(`INSERT INTO sessions
		(token_hash, user_id, csrf_token, ip, user_agent, created_at, expires_at)
		SELECT ?, u.id, ?, ?, ?, ?, ? FROM users u WHERE u.username = ?
		ON CONFLICT(token_hash) DO UPDATE SET user_id=excluded.user_id,
		csrf_token=excluded.csrf_token, ip=excluded.ip, user_agent=excluded.user_agent,
		created_at=excluded.created_at, expires_at=excluded.expires_at`,
		s.TokenHash, s.CSRFToken, s.IP, s.UserAgent, s.CreatedAt, s.ExpiresAt, username)
	return err
} // hotSwapSnapshot swaps the staged snapshot into the live database without
// stopping the server: close the handle (checkpoints and removes the WAL),
// replace the file, reopen. Requests racing the swap see a transient
// failure; run it in a quiet window.
func (a *App) hotSwapSnapshot(o remotepull.Options, sha string) error {
	a.jobMu.Lock()
	defer a.jobMu.Unlock()

	if remotepull.AppliedSHA(a.cfg.DataDir) == sha {
		return nil // another apply already caught up
	}
	staged := filepath.Join(filepath.Dir(o.DBPath), "pull-snapshot.part")

	if err := a.swapDatabaseFile(staged); err != nil {
		return err
	}
	// Operational configuration lives in its own file; just make sure a
	// legacy snapshot cannot reintroduce those keys into the new database.
	a.cleanOpsSettings()
	_ = remotepull.WriteAppliedState(a.cfg.DataDir, sha)
	a.log.Info("hot-swapped database", "sha256", sha)
	return nil
}

// swapDatabaseFile replaces the live database file with src (same
// directory, so renames are atomic). The current handle is closed first:
// that checkpoints the WAL into the main file and removes the WAL side
// files, so a stale WAL can never be replayed over the new content. On a
// failure to open the new file the previous database is restored.
func (a *App) swapDatabaseFile(src string) error {
	a.swapMu.Lock()
	defer a.swapMu.Unlock()

	// Every rendered page is now out of date.
	a.flushPages()

	previous := a.cfg.DBPath + ".pre-replica"
	_ = os.Remove(previous)

	old := a.store.DB
	closeErr := old.Close()
	// old.Close() checkpointed and removed the WAL companions; anything
	// left over would be stale and must not survive the swap. A close
	// error must not abort the swap: the handle is unusable either way, so
	// the swap proceeds and the error travels up with the result.
	_ = os.Remove(a.cfg.DBPath + "-wal")
	_ = os.Remove(a.cfg.DBPath + "-shm")

	rollback := func() {
		a.log.Warn("restoring previous database after failed swap")
	}
	if _, err := os.Stat(a.cfg.DBPath); err == nil {
		if err := os.Rename(a.cfg.DBPath, previous); err != nil {
			return err
		}
	}
	if err := os.Rename(src, a.cfg.DBPath); err != nil {
		_ = os.Rename(previous, a.cfg.DBPath)
		rollback()
		if reopened, err := db.Open(a.cfg.DBPath); err == nil {
			a.store.DB = reopened
		} else {
			a.log.Error("database unavailable after failed swap", "err", err)
		}
		return err
	}
	newDB, err := db.Open(a.cfg.DBPath)
	if err != nil {
		_ = os.Remove(a.cfg.DBPath)
		_ = os.Rename(previous, a.cfg.DBPath)
		rollback()
		if reopened, rerr := db.Open(a.cfg.DBPath); rerr == nil {
			a.store.DB = reopened
		} else {
			a.log.Error("database unavailable after failed swap", "err", rerr)
		}
		return fmt.Errorf("open applied database: %w (close err: %v)", err, closeErr)
	}
	a.store.DB = newDB
	return nil
}

// adminSyncPush saves the target and starts a push job: this site dials
// out to the remote address and restores it from the local backup.
func (a *App) adminSyncPush(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	url := strings.TrimSpace(r.FormValue("sync_remote_url"))
	token := strings.TrimSpace(r.FormValue("sync_remote_token"))
	if url == "" || token == "" {
		http.Redirect(w, r, "/admin/backup?err=admin.sync_missing_target", http.StatusSeeOther)
		return
	}
	if err := a.updateSyncConfig(func(c *localSyncConfig) {
		c.RemoteURL = url
		c.RemoteToken = token
	}); err != nil {
		http.Redirect(w, r, "/admin/backup?err=error.server", http.StatusSeeOther)
		return
	}
	if !a.startSyncJob("push", func(ctx context.Context) {
		res, err := remotepush.Push(ctx, remotepush.PushOptions{
			BaseURL:  url,
			Token:    token,
			DBPath:   a.cfg.DBPath,
			MediaDir: a.cfg.MediaDir(),
		}, a.log)
		if err != nil {
			a.recordSync("还原推送", "失败："+err.Error())
			a.finishSyncJob(false, "", err.Error())
			return
		}
		msg := fmt.Sprintf("推送完成：快照 %v（跳过 %v），媒体文件 %d（跳过 %v）",
			res.SnapshotPushed, res.SnapshotSkipped, res.MediaFiles, res.MediaSkipped)
		a.recordSync("还原推送", msg)
		a.finishSyncJob(true, msg, "")
	}) {
		http.Redirect(w, r, "/admin/backup?err=admin.sync_already_running", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/backup?ok=admin.sync_started", http.StatusSeeOther)
}

// adminRestoreMode toggles restore mode. Enabling it generates a restore
// token: the backup site enters that token (with this site's address) to
// push a restore. Applying a snapshot replaces this site's database, which
// turns restore mode off again.
// setModeKey applies an on/off/refresh action to a mode flag plus its
// single key: on generates a key when none exists, refresh always rotates
// it, off disables the mode and clears the key.
func (a *App) setModeKey(modeKey, action string) error {
	if action != "on" && action != "off" && action != "refresh" {
		return errors.New("action must be on, off or refresh")
	}
	var generated string
	if action == "on" || action == "refresh" {
		tok, err := security.RandomToken(24)
		if err != nil {
			return err
		}
		generated = tok
	}
	return a.updateSyncConfig(func(c *localSyncConfig) {
		mode, token := &c.BackupMode, &c.BackupToken
		if modeKey == "restore_mode" {
			mode, token = &c.RestoreMode, &c.RestoreToken
		}
		switch action {
		case "on":
			if *token == "" {
				*token = generated
			}
			*mode = true
		case "refresh":
			*token = generated
			*mode = true
		case "off":
			*mode = false
			*token = ""
		}
	})
}

// adminBackupMode toggles backup mode (this site may be pulled from) and
// manages its single backup key.
func (a *App) adminBackupMode(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	if err := a.setModeKey("backup_mode", r.FormValue("action")); err != nil {
		http.Redirect(w, r, "/admin/backup?err=error.server", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/backup?ok=admin.saved", http.StatusSeeOther)
}

// adminRestoreMode toggles restore mode (this site may be restored by the
// backup site) and manages its single restore key.
func (a *App) adminRestoreMode(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	if err := a.setModeKey("restore_mode", r.FormValue("action")); err != nil {
		http.Redirect(w, r, "/admin/backup?err=error.server", http.StatusSeeOther)
		return
	}
	a.restoreMu.Lock()
	a.restoreReceiver = nil // invalidate the cached receiver
	a.restoreMu.Unlock()
	http.Redirect(w, r, "/admin/backup?ok=admin.saved", http.StatusSeeOther)
}

// adminSyncInterval saves the automatic backup interval (minutes).
func (a *App) adminSyncInterval(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(r.FormValue("interval_minutes")))
	if err != nil || n < 1 {
		http.Redirect(w, r, "/admin/backup?err=admin.invalid_number", http.StatusSeeOther)
		return
	}
	if err := a.updateSyncConfig(func(c *localSyncConfig) {
		c.IntervalMinutes = n
	}); err != nil {
		http.Redirect(w, r, "/admin/backup?err=error.server", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/backup?ok=admin.saved", http.StatusSeeOther)
}

// syncLoop runs the automatic backup: when a remote target is configured
// and the interval since the last pull attempt has elapsed, it starts the
// same pull job as the admin page button.
func (a *App) syncLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.maybeAutoPull()
		}
	}
}

func (a *App) maybeAutoPull() {
	cfg := a.readSyncConfig()
	if cfg.RestoreMode || cfg.RemoteURL == "" || cfg.RemoteToken == "" {
		return
	}
	interval := time.Duration(cfg.IntervalMinutes) * time.Minute
	entries := a.readHistory()
	var last time.Time
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == "拉取" {
			last = entries[i].Time
			break
		}
	}
	if !last.IsZero() && time.Since(last) < interval {
		return
	}
	a.startPullJob(nil, "")
}

// adminSyncStatus answers the polling request of the backup page with the
// job state and, in restore mode, how many bytes have been received.
func (a *App) adminSyncStatus(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	a.jobMu.Lock()
	job := a.syncJob
	a.jobMu.Unlock()

	resp := map[string]any{"job": job}
	cfg := a.readSyncConfig()
	restoreMode := cfg.RestoreMode
	resp["restore_mode"] = restoreMode
	if restoreMode {
		token := cfg.RestoreToken
		if token != "" {
			resp["restore_token"] = token
		}
		resp["staged"] = map[string]int64{
			"snapshot": stagedSize(filepath.Join(a.cfg.DataDir, "sync-staging", "snapshot.part")),
			"media":    stagedSize(filepath.Join(a.cfg.DataDir, "sync-staging", "media.part")),
		}
		resp["db_sha256"] = fileSHA256(a.cfg.DBPath)
	}
	writeJSON(w, 200, resp)
}

func stagedSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// hotSwapFromImport swaps a staged snapshot (pushed by the backup site
// through the import API) into the running server's database. The server
// holds the data lock, so the file is replaced in process.
func (a *App) hotSwapFromImport(staged string) error {
	if err := a.swapDatabaseFile(staged); err != nil {
		return err
	}
	a.recordSync("接收还原", "已接收备份站点推送的快照")
	return nil
}

// importGate exposes the import API while restore mode is on. Requests are
// authenticated with the restore token (or an administrator API token of
// this site). Applying a snapshot turns restore mode off automatically by
// replacing the settings table with the backup's.
func (a *App) importGate(w http.ResponseWriter, r *http.Request) {
	cfg := a.readSyncConfig()
	if !cfg.RestoreMode {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "restore mode is disabled"})
		return
	}
	token := cfg.RestoreToken
	if token == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "restore mode is disabled"})
		return
	}

	a.restoreMu.Lock()
	if a.restoreReceiver == nil || a.restoreReceiverToken != token {
		receiver, err := remotepush.NewReceiver(remotepush.ReceiverConfig{
			Token:    token,
			DataDir:  a.cfg.DataDir,
			DBPath:   a.cfg.DBPath,
			MediaDir: a.cfg.MediaDir(),
			Swap:     a.hotSwapFromImport,
		})
		if err != nil {
			a.restoreMu.Unlock()
			writeJSON(w, 500, map[string]string{"error": "server error"})
			return
		}
		a.restoreReceiver = receiver
		a.restoreReceiverToken = token
	}
	receiver := a.restoreReceiver
	a.restoreMu.Unlock()

	receiver.ServeHTTP(w, r)
}
