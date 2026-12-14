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
