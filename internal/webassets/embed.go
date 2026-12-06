// Package webassets embeds templates, static assets and themes so the binary
// is self-contained.
package webassets

import "embed"

//go:embed templates/*.html static/* themes/*.css
var FS embed.FS
