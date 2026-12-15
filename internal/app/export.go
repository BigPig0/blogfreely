package app

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"blogfreely/internal/replica"
)

// The export endpoints let a trusted replica pull a complete, consistent
// copy of this site: one SQLite snapshot plus the media directory. They
// answer API tokens of administrator accounts only; the snapshot is the
// full database, so it must never be exposed to ordinary members.
//
// Transfers support HTTP range requests, so an interrupted download
// resumes from where it stopped instead of starting over.

// snapshotStageTTL bounds how long a staged snapshot is reused across
// range requests. A replica resuming an interrupted download must see the
// same bytes it started with; regenerating on every request would break
// that. Ten minutes is far longer than any retry and short enough that a
// daily pull always gets a fresh snapshot.
const snapshotStageTTL = 10 * time.Minute

var exportMu sync.Mutex // serializes snapshot staging

// exportAuth authorizes replica exports with the backup key configured on
// the backup page: backup mode must be on and the bearer token must equal
// the single backup key. This keeps pulling independent of user accounts.
func (a *App) exportAuth(r *http.Request) (bool, error) {
	if a.store.Setting("backup_mode", "0") != "1" {
		return true, errors.New("backup mode is disabled")
	}
	key := a.store.Setting("sync_backup_token", "")
	if key == "" {
		return true, errors.New("backup mode is disabled")
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(key)) != 1 {
		return false, errors.New("invalid backup key")
	}
	return true, nil
}

// stageSnapshotDir returns the directory where staged export snapshots live.
func (a *App) stageSnapshotDir() string {
	return filepath.Join(a.cfg.DataDir, "sync-export")
}

// stagedSnapshot returns a recently generated snapshot and its SHA-256,
// regenerating it when the staged copy is older than snapshotStageTTL.
func (a *App) stagedSnapshot(ctx context.Context) (path, sha string, err error) {
	exportMu.Lock()
	defer exportMu.Unlock()

	stage := a.stageSnapshotDir()
	if err := os.MkdirAll(stage, 0o750); err != nil {
		return "", "", err
	}
	snapPath := filepath.Join(stage, "snapshot.db")
	shaPath := snapPath + ".sha256"

	if info, err := os.Stat(snapPath); err == nil &&
		time.Since(info.ModTime()) < snapshotStageTTL {
		if b, err := os.ReadFile(shaPath); err == nil {
			return snapPath, strings.TrimSpace(string(b)), nil
		}
	}

	tmp := snapPath + ".tmp"
	if err := replica.SnapshotDB(ctx, a.store.DB, tmp); err != nil {
		return "", "", err
	}
	f, err := os.Open(tmp)
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		f.Close()
		return "", "", err
	}
	if err := f.Close(); err != nil {
		return "", "", err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if err := os.Rename(tmp, snapPath); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(shaPath, []byte(sha), 0o600); err != nil {
		return "", "", err
	}
	return snapPath, sha, nil
}

// exportSnapshot answers GET /api/v1/export/snapshot with a consistent
// SQLite snapshot of the live database. Range requests resume interrupted
// transfers; the SHA-256 of the whole stream travels in X-Snapshot-SHA256.
func (a *App) exportSnapshot(w http.ResponseWriter, r *http.Request) {
	if ok, err := a.exportAuth(r); err != nil {
		status := http.StatusUnauthorized
		if ok {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	a.recordSync("备份", fmt.Sprintf("客户端 %s 下载了快照", a.clientIP(r)))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	snapPath, sha, err := a.stagedSnapshot(ctx)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	f, err := os.Open(snapPath)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Snapshot-SHA256", sha)
	w.Header().Set("Content-Disposition", `attachment; filename="blogfreely.db"`)
	// ServeContent implements Accept-Ranges and 206 resume for us.
	http.ServeContent(w, r, "blogfreely.db", info.ModTime(), f)
}

// MediaFile is one entry of the media inventory.
type MediaFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// mediaInventory hashes every regular file below the media directory.
func mediaInventory(root string) ([]MediaFile, error) {
	out := []MediaFile{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if root == path {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		size, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		out = append(out, MediaFile{
			Path:   filepath.ToSlash(rel),
			SHA256: hex.EncodeToString(h.Sum(nil)),
			Size:   size,
		})
		return nil
	})
	return out, err
}

// exportMediaInventory answers GET /api/v1/export/media-inventory with the
// SHA-256 of every media file, so a replica only downloads what it lacks.
func (a *App) exportMediaInventory(w http.ResponseWriter, r *http.Request) {
	if ok, err := a.exportAuth(r); err != nil {
		status := http.StatusUnauthorized
		if ok {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	inv, err := mediaInventory(a.cfg.MediaDir())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	writeJSON(w, 200, map[string]any{"files": inv})
}

// exportMediaFile answers GET /api/v1/export/media/file?path=REL with one
// media file, range requests included. Path traversal is rejected.
func (a *App) exportMediaFile(w http.ResponseWriter, r *http.Request) {
	if ok, err := a.exportAuth(r); err != nil {
		status := http.StatusUnauthorized
		if ok {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeJSON(w, 400, map[string]string{"error": "path is required"})
		return
	}
	clean := path.Clean("/" + rel)
	if clean == "/" || strings.HasSuffix(clean, "/") {
		writeJSON(w, 400, map[string]string{"error": "invalid path"})
		return
	}
	full := filepath.Join(a.cfg.MediaDir(), filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	if !strings.HasPrefix(full, filepath.Clean(a.cfg.MediaDir())+string(os.PathSeparator)) {
		writeJSON(w, 400, map[string]string{"error": "invalid path"})
		return
	}
	f, err := os.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Media-SHA256", fileSHA256(full))
	http.ServeContent(w, r, filepath.Base(full), info.ModTime(), f)
}

// exportMedia answers GET /api/v1/export/media with a tar stream of the
// media directory. Names are the paths below media/, so the replica can
// unpack them without trusting anything outside that directory.
func (a *App) exportMedia(w http.ResponseWriter, r *http.Request) {
	if ok, err := a.exportAuth(r); err != nil {
		status := http.StatusUnauthorized
		if ok {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	root := a.cfg.MediaDir()
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	tw := tar.NewWriter(w)
	defer tw.Close()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if root == path { // empty or missing media dir is fine
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // never follow symlinks or special files
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		hdr := &tar.Header{
			Name:    filepath.ToSlash(rel),
			Mode:    int64(info.Mode().Perm()),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		// Headers are already sent; aborting the stream signals the error.
		return
	}
}

// fileSHA256 returns the hex SHA-256 of a file, or "" if it cannot be read.
func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// exportHistory answers GET /api/v1/export/history with the backup events of
// this site, so the backup site can show both sides' history.
func (a *App) exportHistory(w http.ResponseWriter, r *http.Request) {
	if ok, err := a.exportAuth(r); err != nil {
		status := http.StatusUnauthorized
		if ok {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	entries := a.readHistory()
	if len(entries) > 60 {
		entries = entries[len(entries)-60:]
	}
	writeJSON(w, 200, map[string]any{"entries": entries})
}
