package host

import (
	"strings"
	"time"
)

// ObservedAt renders a snapshot time as RFC 3339, or "" when there is no
// observation to claim.
func ObservedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// ShortText keeps a router-provided message one log line long.
func ShortText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}
