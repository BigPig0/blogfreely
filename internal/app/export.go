package app

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"blogfreely/internal/model"
	"blogfreely/internal/replica"
)

// The export endpoints let a trusted replica pull a complete, consistent
// copy of this site: one SQLite snapshot plus the whole media directory.
// They answer API tokens of administrator accounts only; the snapshot is
// the full database, so it must never be exposed to ordinary members.

func (a *App) exportAdmin(r *http.Request) (*model.User, error) {
	u := a.apiUser(r)
	if u == nil {
		return nil, errors.New("authentication required")
	}
	if !u.IsAdmin() {
		return nil, fmt.Errorf("administrator required")
	}
	return u, nil
}

// exportSnapshot answers GET /api/v1/export/snapshot with a consistent
// SQLite snapshot of the live database (WAL readers do not block writers).
// The SHA-256 of the exact byte stream travels in X-Snapshot-SHA256 so the
// replica can verify the transfer end to end.
func (a *App) exportSnapshot(w http.ResponseWriter, r *http.Request) {
	if _, err := a.exportAdmin(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	tmp, err := os.CreateTemp("", "blogfreely-export-*.db")
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	if err := replica.SnapshotDB(ctx, a.store.DB, tmpPath); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	f, err := os.Open(tmpPath)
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
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Snapshot-SHA256", hex.EncodeToString(hash.Sum(nil)))
	w.Header().Set("Content-Length", fmt.Sprint(info.Size()))
	w.Header().Set("Content-Disposition", `attachment; filename="blogfreely.db"`)
	_, _ = io.Copy(w, f)
}

// exportMedia answers GET /api/v1/export/media with a tar stream of the
// media directory. Names are the paths below media/, so the replica can
// unpack them without trusting anything outside that directory.
func (a *App) exportMedia(w http.ResponseWriter, r *http.Request) {
	if _, err := a.exportAdmin(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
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
