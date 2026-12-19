// Package remotepush moves a full site copy from a backup site to a
// (re)deployed primary over HTTP, initiated by the backup site: the backup
// usually sits behind NAT without a public address, so it dials out to the
// primary and pushes its snapshot and media through the admin API.
//
// Transfers are incremental and resumable: the receiver reports what it
// already has (current database SHA-256, media inventory, staged byte
// counts), only missing data travels, and interrupted transfers continue
// at their byte offset.
package remotepush

import (
	"archive/tar"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"blogfreely/internal/db"
	"blogfreely/internal/replica"
	"blogfreely/internal/security"
)

// ReceiverConfig describes the site that receives a restore.
type ReceiverConfig struct {
	Token    string // API token of an administrator, or the bootstrap token
	DataDir  string
	DBPath   string
	MediaDir string
	// Swap, when set, replaces the live database with the staged snapshot
	// in process (close handle, rename, reopen). Receivers embedded in a
	// running web server must provide it, because the data lock is already
	// held by that server. Without it the receiver takes the data lock
	// itself, which requires serve/standby to be stopped.
	Swap func(stagedPath string) error
}

const (
	kindSnapshot = "snapshot"
	kindMedia    = "media"
	// chunkSize is the accepted body size per staging request.
	chunkSize = 2 << 20
)

// Receiver implements the import API used during a redeploy restore:
//
//	GET  /api/v1/import/status  — what the receiver already has
//	POST /api/v1/import/stage   — append bytes (?kind=&offset=)
//	POST /api/v1/import/commit  — verify staged data and apply it
//	POST /api/v1/import/abort   — discard staged data (?kind=)
//
// Run it with `blogfreely sync-receive` while the web service is stopped:
// applying a snapshot takes the data lock, which serve holds.
type Receiver struct {
	cfg    ReceiverConfig
	mu     sync.Mutex // serializes staging writes
	secret string     // sha256 hex of the accepted token

	// db hash cache keyed by file size and modification time. The database
	// can be tens of megabytes; recomputing it on every status poll while a
	// transfer is in flight is needless I/O.
	dbSize  int64
	dbMod   time.Time
	dbSHA   string
	dbCache bool
}

// NewReceiver validates the configuration and returns a receiver. The
// token may be empty, in which case only tokens stored in the restored
// database's api_tokens table are accepted once a snapshot has been
// applied; for a first restore from an empty site pass a bootstrap token.
func NewReceiver(cfg ReceiverConfig) (*Receiver, error) {
	if cfg.DBPath == "" || cfg.DataDir == "" || cfg.MediaDir == "" {
		return nil, errors.New("receiver data paths are empty")
	}
	sum := sha256.Sum256([]byte(cfg.Token))
	return &Receiver{cfg: cfg, secret: hex.EncodeToString(sum[:])}, nil
}

func (rc *Receiver) stagingDir() string {
	return filepath.Join(rc.cfg.DataDir, "sync-staging")
}

func (rc *Receiver) stagingPath(kind string) string {
	return filepath.Join(rc.stagingDir(), kind+".part")
}

// ServeHTTP authorizes the request and dispatches it to the import
// handlers.
func (rc *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Snapshot and media uploads can take far longer than the server's
	// default write timeout on a slow link; stream without a deadline.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if !rc.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/import/status":
		rc.handleStatus(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/import/stage":
		rc.handleStage(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/import/commit":
		rc.handleCommit(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/import/abort":
		rc.handleAbort(w, r)
	default:
		writeJSON(w, 404, map[string]string{"error": "not found"})
	}
}

// authorized accepts the configured token (Bearer form). The token is
// either a bootstrap token printed at receiver startup or, once the site
// has been restored, any administrator API token of the restored database.
func (rc *Receiver) authorized(r *http.Request) bool {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(rc.secret)) == 1 {
		return true
	}
	// Fall back to the restored database's admin tokens, if it exists.
	if ro, err := db.OpenReadOnly(rc.cfg.DBPath); err == nil {
		defer ro.Close()
		var n int
		if err := ro.QueryRow(`SELECT count(*) FROM api_tokens t
			JOIN users u ON u.id = t.user_id AND u.role='admin' AND u.status='active'
			WHERE t.token_hash = ?`, hashToken(token)).Scan(&n); err == nil && n > 0 {
			return true
		}
	}
	return false
}

func hashToken(token string) string {
	return security.TokenHash(token)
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

// handleStatus reports the applied database SHA-256, the media inventory
// and how many bytes are already staged, so the sender can resume an
// interrupted transfer or skip work entirely.
func (rc *Receiver) handleStatus(w http.ResponseWriter, r *http.Request) {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	resp := map[string]any{
		"staged": map[string]int64{kindSnapshot: 0, kindMedia: 0},
		"media":  []map[string]any{},
	}
	if sha := rc.databaseSHA(); sha != "" {
		resp["db_sha256"] = sha
	}
	for _, kind := range []string{kindSnapshot, kindMedia} {
		if info, err := os.Stat(rc.stagingPath(kind)); err == nil {
			resp["staged"].(map[string]int64)[kind] = info.Size()
		}
	}
	inv, err := mediaInventory(rc.cfg.MediaDir)
	if err == nil {
		resp["media"] = inv
	}
	writeJSON(w, 200, resp)
}

// databaseSHA returns the current database digest, reusing the previous
// result while the file's size and modification time are unchanged. Callers
// hold rc.mu.
func (rc *Receiver) databaseSHA() string {
	info, err := os.Stat(rc.cfg.DBPath)
	if err != nil {
		return ""
	}
	if rc.dbCache && rc.dbSize == info.Size() && rc.dbMod.Equal(info.ModTime()) {
		return rc.dbSHA
	}
	sha := fileSHA256(rc.cfg.DBPath)
	if sha == "" {
		return ""
	}
	rc.dbSize = info.Size()
	rc.dbMod = info.ModTime()
	rc.dbSHA = sha
	rc.dbCache = true
	return sha
}

// handleStage appends the request body to the staged file for kind,
// expecting the current staged size to equal ?offset=. A mismatch is
// reported as 409 with the actual size so the sender can seek and retry.
func (rc *Receiver) handleStage(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != kindSnapshot && kind != kindMedia {
		writeJSON(w, 400, map[string]string{"error": "kind must be snapshot or media"})
		return
	}
	var offset int64
	if _, err := fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset); err != nil || offset < 0 {
		writeJSON(w, 400, map[string]string{"error": "offset must be a non-negative number"})
		return
	}
	if r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/octet-stream")
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()

	if err := os.MkdirAll(rc.stagingDir(), 0o750); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	var current int64
	if info, err := os.Stat(rc.stagingPath(kind)); err == nil {
		current = info.Size()
	}
	if current != offset {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "offset mismatch", "size": current})
		return
	}
	if err := os.MkdirAll(filepath.Dir(rc.stagingPath(kind)), 0o750); err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	f, err := os.OpenFile(rc.stagingPath(kind), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, chunkSize+1))
	f.Close()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "server error"})
		return
	}
	if n > chunkSize {
		// roll back the extra byte read
		if err := os.Truncate(rc.stagingPath(kind), offset+chunkSize); err != nil {
			writeJSON(w, 500, map[string]string{"error": "server error"})
			return
		}
		writeJSON(w, 413, map[string]string{"error": "chunk too large"})
		return
	}
	writeJSON(w, 200, map[string]any{"size": offset + n})
}

// handleCommit verifies the staged bytes against the declared SHA-256 and
// applies them: a snapshot is checked with db.Verify and atomically
// replaces the database, a media tar is extracted into the media dir.
func (rc *Receiver) handleCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind   string `json:"kind"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Kind != kindSnapshot && body.Kind != kindMedia {
		writeJSON(w, 400, map[string]string{"error": "kind must be snapshot or media"})
		return
	}
	if body.SHA256 == "" {
		writeJSON(w, 400, map[string]string{"error": "sha256 is required"})
		return
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()

	staged := rc.stagingPath(body.Kind)
	if sha := fileSHA256(staged); sha == "" || sha != body.SHA256 {
		var size int64
		if info, err := os.Stat(staged); err == nil {
			size = info.Size()
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "staged data does not match", "staged_size": size})
		return
	}
	if info, err := os.Stat(staged); err != nil || info.Size() != body.Size {
		var size int64
		if info != nil {
			size = info.Size()
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "staged size does not match", "staged_size": size})
		return
	}

	switch body.Kind {
	case kindSnapshot:
		if err := db.Verify(staged); err != nil {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("verify snapshot: %v", err)})
			return
		}
		if rc.cfg.Swap != nil {
			// Embedded receiver: the web server swaps its own database in
			// process (the data lock is already held by it).
			if err := rc.cfg.Swap(staged); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			rc.dbCache = false
			// The staged file must be discarded, otherwise a later push with
			// new data would resume/commit against the stale bytes.
			_ = os.Remove(staged)
			// Restore mode and its token live in sync-config.json, so they
			// survive the snapshot swap without being written back into the
			// database (where later exports would leak them).
			writeJSON(w, 200, map[string]any{"applied": body.Kind, "sha256": body.SHA256})
			return
		}
		lock, err := db.LockFile(rc.cfg.DBPath + ".lock")
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "data directory is in use; stop serve/standby first"})
			return
		}
		defer lock.Unlock()
		if err := replica.InstallDatabase(rc.cfg.DBPath, staged); err != nil {
			writeJSON(w, 500, map[string]string{"error": "server error"})
			return
		}
		_ = os.Remove(staged + "-wal")
		_ = os.Remove(staged + "-shm")
		rc.dbCache = false
		writeJSON(w, 200, map[string]any{"applied": body.Kind, "sha256": body.SHA256})
	case kindMedia:
		f, err := os.Open(staged)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "server error"})
			return
		}
		defer f.Close()
		if err := os.MkdirAll(rc.cfg.MediaDir, 0o750); err != nil {
			writeJSON(w, 500, map[string]string{"error": "server error"})
			return
		}
		n, err := extractTar(f, rc.cfg.MediaDir)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("extract media: %v", err)})
			return
		}
		writeJSON(w, 200, map[string]any{"applied": body.Kind, "files": n})
	}
	_ = os.Remove(staged)
}

// handleAbort discards staged data for one kind.
func (rc *Receiver) handleAbort(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != kindSnapshot && kind != kindMedia {
		writeJSON(w, 400, map[string]string{"error": "kind must be snapshot or media"})
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	_ = os.Remove(rc.stagingPath(kind))
	writeJSON(w, 200, map[string]string{"aborted": kind})
}

// InventoryFile is one entry of a media inventory.
type InventoryFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// mediaInventory hashes every regular file below root.
func mediaInventory(root string) ([]InventoryFile, error) {
	out := []InventoryFile{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if root == p {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		size, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		out = append(out, InventoryFile{
			Path:   filepath.ToSlash(rel),
			SHA256: hex.EncodeToString(h.Sum(nil)),
			Size:   size,
		})
		return nil
	})
	return out, err
}

// extractTar unpacks a tar of media files below mediaDir. Only plain
// regular files are extracted; names are confined to mediaDir and existing
// symlinked components are rejected so extraction can never write outside
// the media directory.
func extractTar(r io.Reader, mediaDir string) (int, error) {
	root, err := filepath.Abs(mediaDir)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return 0, err
	}
	tr := tar.NewReader(r)
	count := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return count, nil
		}
		if err != nil {
			return count, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := hdr.Name
		if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
			return count, fmt.Errorf("invalid media entry: %q", hdr.Name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == "" || part == "." || part == ".." {
				return count, fmt.Errorf("entry escapes media dir: %s", hdr.Name)
			}
		}
		rel := filepath.FromSlash(name)
		dest := filepath.Join(root, rel)
		if !strings.HasPrefix(dest, root+string(os.PathSeparator)) {
			return count, fmt.Errorf("entry escapes media dir: %s", hdr.Name)
		}
		if err := ensureMediaParents(root, filepath.Dir(rel)); err != nil {
			return count, err
		}
		if info, err := os.Lstat(dest); err == nil && !info.Mode().IsRegular() {
			return count, fmt.Errorf("media destination is not a regular file: %s", hdr.Name)
		} else if err != nil && !os.IsNotExist(err) {
			return count, err
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
		if err != nil {
			return count, err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return count, err
		}
		if err := f.Close(); err != nil {
			return count, err
		}
		count++
	}
}

// ensureMediaParents creates the directories below root needed for rel and
// rejects any existing component that is a symlink or not a directory.
func ensureMediaParents(root, rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	cur := root
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid media directory path")
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0o750); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("media path component is not a directory")
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
