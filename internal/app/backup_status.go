package app

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"blogfreely/internal/remotepull"
)

// BackupView is everything the backup & restore page shows. Operational
// configuration comes from the local sync-config.json (never from the
// database), history from sync-history.json.
type BackupView struct {
	SyncRemoteURL   string
	Job             SyncJob
	BackupMode      bool
	BackupToken     string
	RestoreMode     bool
	RestoreToken    string
	History         []HistoryEntry
	StagedSnapshot  int64
	StagedMedia     int64
	AppliedSHA      string
	PulledAt        time.Time
	IntervalMinutes int
}

func (a *App) adminBackup(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	ov := a.readSyncConfig()
	view := &BackupView{
		SyncRemoteURL:   ov.RemoteURL,
		BackupMode:      ov.BackupMode,
		BackupToken:     ov.BackupToken,
		RestoreMode:     ov.RestoreMode,
		RestoreToken:    ov.RestoreToken,
		IntervalMinutes: ov.IntervalMinutes,
		History:         a.recentHistory(),
		StagedSnapshot:  stagedSize(filepath.Join(a.cfg.DataDir, "sync-staging", "snapshot.part")),
		StagedMedia:     stagedSize(filepath.Join(a.cfg.DataDir, "sync-staging", "media.part")),
		AppliedSHA:      remotepull.AppliedSHA(a.cfg.DataDir),
	}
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
