// Package webassets embeds templates, static assets and themes so the binary
// is self-contained.
package webassets

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"strings"
	"sync"
)

//go:embed templates/*.html static/* themes/*.css
var FS embed.FS

var hashCache sync.Map // file name -> content hash ("" when missing)

// Hash returns a short content hash of an embedded file, or "" when the file
// does not exist. Results are cached for the lifetime of the process.
func Hash(name string) string {
	if v, ok := hashCache.Load(name); ok {
		return v.(string)
	}
	b, err := FS.ReadFile(name)
	h := ""
	if err == nil {
		sum := sha256.Sum256(b)
		h = hex.EncodeToString(sum[:6])
	}
	hashCache.Store(name, h)
	return h
}

// URL appends the content hash of an embedded file to its URL, so the asset
// can be cached forever without ever going stale. Unknown paths are returned
// unchanged, and already-versioned URLs stay as they are.
func URL(path string) string {
	if path == "" || strings.Contains(path, "?v=") {
		return path
	}
	h := Hash(strings.TrimPrefix(path, "/"))
	if h == "" {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "v=" + h
}
