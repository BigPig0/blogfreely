package app

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"blogfreely/internal/remotepull"
)

// BackupView is the read-only replication summary shown in the admin area.
// It only reads local files; fetching the remote manifest stays in the
// `status -remote` command so the page never blocks on S3.
type BackupView struct {
	Role      string
	Enabled   bool
	Endpoint  string
	Bucket    string
	Prefix    string
	Interval  int
	Poll      int
	Retention int

	DBPath string
	DBSize int64

	LastUploadKey string
	LastUploadAt  time.Time
	LastError     string
	LastErrorAt   time.Time
	AppliedKey    string
	AppliedAt     time.Time

	// Remote pull/push (admin UI actions).
	SyncRemoteURL  string
	HasSyncToken   bool
	Job            SyncJob
	BackupMode     bool
	BackupToken    string
	RestoreMode    bool
	RestoreToken   string
	History        []HistoryEntry
	StagedSnapshot int64
	StagedMedia    int64
	AppliedSHA     string
	PulledAt       time.Time
}

type replicaState struct {
	AppliedKey    string    `json:"applied_key"`
	AppliedAt     time.Time `json:"applied_at"`
	LastUploadKey string    `json:"last_upload_key"`
	LastUploadAt  time.Time `json:"last_upload_at"`
	LastError     string    `json:"last_error"`
	LastErrorAt   time.Time `json:"last_error_at"`
}

func (a *App) adminBackup(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	view := &BackupView{
		Role:      a.cfg.Backup.Role,
		Enabled:   a.cfg.Backup.Enabled,
		Endpoint:  a.cfg.Backup.S3.Endpoint,
		Bucket:    a.cfg.Backup.S3.Bucket,
		Prefix:    a.cfg.Backup.S3.Prefix,
		Interval:  a.cfg.Backup.IntervalMinutes,
		Poll:      a.cfg.Backup.PollSeconds,
		Retention: a.cfg.Backup.Retention,
		DBPath:    a.cfg.DBPath,
	}
	if info, err := os.Stat(a.cfg.DBPath); err == nil {
		view.DBSize = info.Size()
	}
	if data, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "replica-state.json")); err == nil {
		var state replicaState
		if json.Unmarshal(data, &state) == nil {
			view.AppliedKey = state.AppliedKey
			view.AppliedAt = state.AppliedAt
			view.LastUploadKey = state.LastUploadKey
			view.LastUploadAt = state.LastUploadAt
			view.LastError = state.LastError
			view.LastErrorAt = state.LastErrorAt
		}
	}
	view.SyncRemoteURL = a.store.Setting("sync_remote_url", "")
	view.HasSyncToken = a.store.Setting("sync_remote_token", "") != ""
	view.BackupMode = a.store.Setting("backup_mode", "0") == "1"
	view.BackupToken = a.store.Setting("sync_backup_token", "")
	view.RestoreMode = a.store.Setting("restore_mode", "0") == "1"
	view.RestoreToken = a.store.Setting("sync_restore_token", "")
	view.History = a.recentHistory()
	view.StagedSnapshot = stagedSize(filepath.Join(a.cfg.DataDir, "sync-staging", "snapshot.part"))
	view.StagedMedia = stagedSize(filepath.Join(a.cfg.DataDir, "sync-staging", "media.part"))
	view.AppliedSHA = remotepull.AppliedSHA(a.cfg.DataDir)
	if data, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "pull-state.json")); err == nil {
		var ps struct {
			AppliedSHA string    `json:"applied_sha256"`
			AppliedAt  time.Time `json:"applied_at"`
		}
		if json.Unmarshal(data, &ps) == nil {
			if ps.AppliedSHA != "" {
				view.AppliedSHA = ps.AppliedSHA
			}
			view.PulledAt = ps.AppliedAt
		}
	}

	a.jobMu.Lock()
	view.Job = a.syncJob
	a.jobMu.Unlock()

	a.render(w, r, 200, "admin_backup", &Page{
		Title:  a.i18n.T(currentLang(r), "admin.backup"),
		User:   u,
		Backup: view,
	})
}
