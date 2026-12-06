package gateway

// hostOf is the only way a URL is shown in logs and errors. Moved out of gateway.go unchanged.

import "strings"

// hostOf returns only the host of a URL for logs and errors (never the query or path).
func hostOf(raw string) string {
	if i := strings.Index(raw, "://"); i >= 0 {
		raw = raw[i+3:]
	}
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		raw = raw[:i]
	}
	return raw
}
