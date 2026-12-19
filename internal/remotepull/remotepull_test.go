package remotepull

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"blogfreely/internal/db"
	"blogfreely/internal/replica"
)

// TestPullAppliesSnapshotAndMedia runs the full pull chain against an
// in-process server that mimics the admin export API: snapshot download,
// verification, media extraction and the up-to-date short circuit.
func TestPullAppliesSnapshotAndMedia(t *testing.T) {
	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, "src.db")
	database, err := db.Open(srcDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO settings (key, value) VALUES ('pull_test', '1')`); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "media", "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "media", "hello.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "media", "sub", "pic.txt"), []byte("pic"), 0o600); err != nil {
		t.Fatal(err)
	}

	remoteNames := []string{"hello.txt", "sub/pic.txt"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/export/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ro, err := db.OpenReadOnly(srcDB)
		if err != nil {
			t.Errorf("open read-only: %v", err)
			return
		}
		defer ro.Close()
		tmp := filepath.Join(t.TempDir(), "snap.db")
		if err := replica.SnapshotDB(r.Context(), ro, tmp); err != nil {
			t.Errorf("snapshot: %v", err)
			return
		}
		f, err := os.Open(tmp)
		if err != nil {
			t.Errorf("open snapshot: %v", err)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			t.Errorf("stat snapshot: %v", err)
			return
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			t.Errorf("hash snapshot: %v", err)
			return
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Errorf("seek snapshot: %v", err)
			return
		}
		w.Header().Set("X-Snapshot-SHA256", hex.EncodeToString(h.Sum(nil)))
		w.Header().Set("Content-Length", fmt.Sprint(info.Size()))
		_, _ = io.Copy(w, f)
	})
	mux.HandleFunc("GET /api/v1/export/media-inventory", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		files := []map[string]any{}
		for _, name := range remoteNames {
			content, err := os.ReadFile(filepath.Join(srcDir, "media", filepath.FromSlash(name)))
			if err != nil {
				t.Errorf("read media: %v", err)
				return
			}
			sum := sha256.Sum256(content)
			files = append(files, map[string]any{
				"path":   name,
				"sha256": hex.EncodeToString(sum[:]),
				"size":   len(content),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
	})
	mux.HandleFunc("GET /api/v1/export/media/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		name := r.URL.Query().Get("path")
		content, err := os.ReadFile(filepath.Join(srcDir, "media", filepath.FromSlash(name)))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})
	mux.HandleFunc("GET /api/v1/export/media", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		tw := tar.NewWriter(w)
		defer tw.Close()
		for _, name := range remoteNames {
			content, err := os.ReadFile(filepath.Join(srcDir, "media", filepath.FromSlash(name)))
			if err != nil {
				t.Errorf("read media: %v", err)
				return
			}
			if err := tw.WriteHeader(&tar.Header{
				Name: name, Mode: 0o600, Size: int64(len(content)),
			}); err != nil {
				t.Errorf("tar header: %v", err)
				return
			}
			if _, err := tw.Write(content); err != nil {
				t.Errorf("tar write: %v", err)
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tgt := t.TempDir()
	o := Options{
		BaseURL:  srv.URL,
		Token:    "tok",
		DataDir:  filepath.Join(tgt, "data"),
		DBPath:   filepath.Join(tgt, "data", "blogfreely.db"),
		MediaDir: filepath.Join(tgt, "data", "media"),
	}

	if err := os.MkdirAll(filepath.Join(o.MediaDir, "old"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.MediaDir, "stale.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.MediaDir, "old", "orphan.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Pull(context.Background(), o, slog.Default())
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !res.Changed || res.MediaFiles != 2 {
		t.Fatalf("result = %+v, want changed with 2 media files", res)
	}
	if err := db.Verify(o.DBPath); err != nil {
		t.Fatalf("verify applied db: %v", err)
	}

	applied, err := db.OpenReadOnly(o.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	var v string
	if err := applied.QueryRow(
		`SELECT value FROM settings WHERE key='pull_test'`).Scan(&v); err != nil {
		t.Fatalf("query applied db: %v", err)
	}
	applied.Close()
	if v != "1" {
		t.Fatalf("applied db content mismatch: %q", v)
	}
	if got, err := os.ReadFile(filepath.Join(o.MediaDir, "sub", "pic.txt")); err != nil || string(got) != "pic" {
		t.Fatalf("media content: %q, %v", got, err)
	}
	for _, stale := range []string{"stale.txt", filepath.Join("old", "orphan.txt")} {
		if _, err := os.Stat(filepath.Join(o.MediaDir, stale)); !os.IsNotExist(err) {
			t.Fatalf("stale media %s was not removed: %v", stale, err)
		}
	}

	res2, err := Pull(context.Background(), o, slog.Default())
	if err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if res2.Changed {
		t.Fatalf("second pull rewrote an identical database")
	}

	// Deleting a file on the remote must remove it locally on the next pull.
	remoteNames = []string{"hello.txt"}
	if _, err := Pull(context.Background(), o, slog.Default()); err != nil {
		t.Fatalf("third pull: %v", err)
	}
	if _, err := os.Stat(filepath.Join(o.MediaDir, "sub", "pic.txt")); !os.IsNotExist(err) {
		t.Fatalf("remote-deleted media still exists locally: %v", err)
	}

	if _, err := Pull(context.Background(), Options{
		BaseURL: srv.URL, Token: "wrong",
		DataDir: o.DataDir, DBPath: o.DBPath, MediaDir: o.MediaDir,
	}, slog.Default()); err == nil {
		t.Fatalf("pull with a wrong token succeeded")
	}
}

func TestDownloadResetsOversizedPartialOn416(t *testing.T) {
	content := []byte("fresh snapshot bytes")
	sum := sha256.Sum256(content)
	wantSHA := hex.EncodeToString(sum[:])
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("X-Snapshot-SHA256", wantSHA)
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "pull-snapshot.part")
	if err := os.WriteFile(path, []byte("a stale partial file that is much larger"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	sha, size, err := downloadResumable(context.Background(), client, srv.URL, "tok", path, slog.Default())
	if err != nil {
		t.Fatalf("download after 416: %v", err)
	}
	if sha != wantSHA || size != int64(len(content)) {
		t.Fatalf("download = %q %d, want %q %d", sha, size, wantSHA, len(content))
	}
	if requests < 2 {
		t.Fatalf("expected a retry after 416, got %d request(s)", requests)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(content) {
		t.Fatalf("downloaded bytes = %q, %v", got, err)
	}
}

func TestMediaDestinationRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	good, err := mediaDestination(root, "2026/01/pic.png")
	if err != nil {
		t.Fatalf("valid path rejected: %v", err)
	}
	want := filepath.Join(root, "2026", "01", "pic.png")
	if good != want {
		t.Fatalf("destination = %q, want %q", good, want)
	}
	for _, bad := range []string{"", "../outside", "a/../../outside", "/etc/passwd", "a//b", `a\..\b`, "a/./b"} {
		if dest, err := mediaDestination(root, bad); err == nil {
			t.Fatalf("path %q accepted as %q", bad, dest)
		}
	}
}
