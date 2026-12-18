package app

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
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
// copy of this site: one SQLite snapshot plus the media directory. They are
// authorized with the backup key from the backup page: backup mode must be
// enabled and the bearer token must equal that single backup key. The
// snapshot is the full database, so it must never be exposed to ordinary
// members.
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
	cfg := a.readSyncConfig()
	if !cfg.BackupMode {
		return true, errors.New("backup mode is disabled")
	}
	key := cfg.BackupToken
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

type snapshotMeta struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

func (a *App) snapshotMetaPath() string {
	return filepath.Join(a.stageSnapshotDir(), "current.json")
}

// openStagedSnapshot returns an open handle to a recently generated snapshot
// together with its SHA-256. Snapshots are published as immutable files named
// by their hash and referenced from a small metadata file written atomically,
// so the database bytes and the advertised checksum can never disagree. The
// file is opened while exportMu is held; subsequent cleanups can unlink it
// without affecting the open descriptor.
func (a *App) openStagedSnapshot(ctx context.Context) (*os.File, os.FileInfo, string, error) {
	exportMu.Lock()
	defer exportMu.Unlock()

	stage := a.stageSnapshotDir()
	if err := os.MkdirAll(stage, 0o750); err != nil {
		return nil, nil, "", err
	}

	metaPath := a.snapshotMetaPath()
	var meta snapshotMeta
	if b, err := os.ReadFile(metaPath); err == nil && json.Unmarshal(b, &meta) == nil &&
		strings.HasPrefix(meta.File, "snapshot-") && strings.HasSuffix(meta.File, ".db") &&
		filepath.Base(meta.File) == meta.File && meta.SHA256 != "" {
		snapPath := filepath.Join(stage, meta.File)
		if info, err := os.Stat(snapPath); err == nil && time.Since(info.ModTime()) < snapshotStageTTL {
			if f, err := os.Open(snapPath); err == nil {
				a.cleanupStagedSnapshotsLocked(stage, meta.File)
				return f, info, meta.SHA256, nil
			}
		}
	}

	tmp := filepath.Join(stage, fmt.Sprintf(".snapshot-%d.tmp", time.Now().UnixNano()))
	_ = os.Remove(tmp)
	if err := replica.SnapshotDB(ctx, a.store.DB(), tmp); err != nil {
		_ = os.Remove(tmp)
		return nil, nil, "", err
	}
	defer os.Remove(tmp)
	_ = os.Chmod(tmp, 0o600)
	f, err := os.Open(tmp)
	if err != nil {
		return nil, nil, "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		f.Close()
		return nil, nil, "", err
	}
	if err := f.Close(); err != nil {
		return nil, nil, "", err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	name := "snapshot-" + sha + ".db"
	finalPath := filepath.Join(stage, name)
	if err := os.Rename(tmp, finalPath); err != nil {
		return nil, nil, "", err
	}
	meta = snapshotMeta{File: name, SHA256: sha}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, "", err
	}
	if err := writeFileAtomic(metaPath, metaBytes, 0o600); err != nil {
		return nil, nil, "", err
	}
	a.cleanupStagedSnapshotsLocked(stage, name)
	openFile, err := os.Open(finalPath)
	if err != nil {
		return nil, nil, "", err
	}
	info, err := openFile.Stat()
	if err != nil {
		openFile.Close()
		return nil, nil, "", err
	}
	return openFile, info, sha, nil
}

// cleanupStagedSnapshotsLocked removes obsolete generated snapshots. The
// caller holds exportMu.
func (a *App) cleanupStagedSnapshotsLocked(stage, keep string) {
	entries, err := os.ReadDir(stage)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if name == keep || entry.IsDir() {
			continue
		}
		if strings.HasPrefix(name, "snapshot-") && strings.HasSuffix(name, ".db") {
			_ = os.Remove(filepath.Join(stage, name))
			continue
		}
		if strings.HasPrefix(name, ".snapshot-") && strings.HasSuffix(name, ".tmp") {
			if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(stage, name))
			}
		}
	}
}

// exportSnapshot answers GET /api/v1/export/snapshot with a consistent
// SQLite snapshot of the live database. Range requests resume interrupted
// transfers; the SHA-256 of the whole stream travels in X-Snapshot-SHA256.
func extendWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

func extendReadDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

func (a *App) exportSnapshot(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w)
	if ok, err := a.exportAuth(r); err != nil {
		status := http.StatusUnauthorized
		if ok {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if r.Method == http.MethodGet {
		a.recordSync("备份", fmt.Sprintf("客户端 %s 下载了快照", a.clientIP(r)))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	f, info, sha, err := a.openStagedSnapshot(ctx)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	defer f.Close()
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
		if !d.Type().IsRegular() || d.Type()&os.ModeSymlink != 0 {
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
	extendWriteDeadline(w)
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
	full, err := confinedMediaPath(a.cfg.MediaDir(), rel)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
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
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Media-SHA256", hex.EncodeToString(h.Sum(nil)))
	http.ServeContent(w, r, filepath.Base(full), info.ModTime(), f)
}

// confinedMediaPath resolves rel below root, rejecting traversal, symlinks
// and non-regular files so export cannot escape the media directory.
func confinedMediaPath(root, rel string) (string, error) {
	if strings.ContainsRune(rel, '\x00') {
		return "", errors.New("invalid path")
	}
	clean := path.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	if clean == "/" || strings.HasSuffix(rel, "/") {
		return "", errors.New("invalid path")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", err
		}
		return "", err
	}
	full := filepath.Join(rootAbs, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	// Reject symlinks at every component, not only the final path.
	relPath := filepath.FromSlash(strings.TrimPrefix(clean, "/"))
	cur := rootAbs
	for _, part := range strings.Split(relPath, string(os.PathSeparator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("invalid path")
		}
	}
	fullReal, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(fullReal, rootReal+string(os.PathSeparator)) {
		return "", errors.New("invalid path")
	}
	info, err := os.Lstat(fullReal)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("invalid path")
	}
	return fullReal, nil
}

// exportMedia answers GET /api/v1/export/media with a tar stream of the
// media directory. Names are the paths below media/, so the replica can
// unpack them without trusting anything outside that directory.
func (a *App) exportMedia(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w)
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
		hdr := &tar.Header{
			Name:    filepath.ToSlash(rel),
			Mode:    int64(info.Mode().Perm()),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			f.Close()
			return err
		}
		_, err = io.Copy(tw, f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		return closeErr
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
