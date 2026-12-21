package app

import "strings"

// sanitizeCustomCSS rejects input that can escape the inline <style> element
// or pull remote resources into every page of a blog. The value is inserted
// with template.CSS, so an HTML closing tag here would let any blog author
// inject markup into the site origin.
func sanitizeCustomCSS(css string) (string, bool) {
	lower := strings.ToLower(css)
	for _, bad := range []string{
		"<", "@import", "expression(", "javascript:", "behavior:", "-moz-binding",
	} {
		if strings.Contains(lower, bad) {
			return "", false
		}
	}
	for _, r := range css {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' && r != '\f' {
			return "", false
		}
		if r == 0x7f {
			return "", false
		}
	}
	return css, true
}

// sanitizeSiteLogo validates the site logo setting: empty, an absolute
// /path (e.g. /media/2026/12/x.png) or an http(s) URL.
func sanitizeSiteLogo(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if strings.ContainsAny(s, "\"'<> ") {
			return "", false
		}
		return s, true
	}
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") && !strings.ContainsAny(s, "\"'<> ") {
		return s, true
	}
	return "", false
}
