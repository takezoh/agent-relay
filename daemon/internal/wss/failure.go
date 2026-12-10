package wss

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// StatusError is an HTTP answer to the WebSocket upgrade request (anything but
// 101). It carries what the operator needs to tell a missing route (404 from the
// relay), an Access refusal (403) and an edge failure (5xx) apart: the status,
// Cloudflare's ray id, and a short, single-line snippet of the body. None of
// these hold the Service Token: they are what the server sent back.
type StatusError struct {
	Code int
	// Ray is the `cf-ray` response header, empty when the answer has none.
	Ray string
	// Body is a short snippet of the response body (see BodySnippet).
	Body string
}

func (e *StatusError) Error() string {
	text := fmt.Sprintf("handshake returned HTTP %d", e.Code)
	if e.Ray != "" {
		text += " (cf-ray " + e.Ray + ")"
	}
	if e.Body != "" {
		text += ": " + e.Body
	}
	return text
}

// MaxBodySnippet bounds the body text a StatusError keeps, in runes.
const MaxBodySnippet = 200

// statusErrorFrom reads a failed upgrade response. coder/websocket keeps at most
// the first 1024 bytes of the body for this purpose; the read is bounded again
// here so a different dialer cannot make it unbounded.
func statusErrorFrom(resp *http.Response) *StatusError {
	out := &StatusError{Code: resp.StatusCode, Ray: strings.TrimSpace(resp.Header.Get("Cf-Ray"))}
	if resp.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		out.Body = BodySnippet(raw)
	}
	return out
}

var htmlTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// BodySnippet turns a response body into one short line for a log: an HTML page
// is reduced to its <title> (Cloudflare's error pages say what failed there),
// control characters are dropped, runs of white space become one space, and the
// result is cut to MaxBodySnippet runes.
func BodySnippet(raw []byte) string {
	text := string(raw)
	if m := htmlTitle.FindStringSubmatch(text); m != nil {
		text = m[1]
	}
	var b strings.Builder
	space := false
	n := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if space {
			b.WriteByte(' ')
			n++
			space = false
		}
		if n >= MaxBodySnippet {
			b.WriteString("…")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// sensitiveHeader says whether a request header's value is a credential that
// must never appear in a log line.
func sensitiveHeader(name string) bool {
	canonical := http.CanonicalHeaderKey(name)
	switch canonical {
	case "Authorization", "Cookie", "Cf-Access-Client-Id", "Cf-Access-Client-Secret", "Cf-Access-Token":
		return true
	}
	lower := strings.ToLower(canonical)
	return strings.Contains(lower, "secret") || strings.Contains(lower, "token")
}

// Describe renders a connection failure for the log: the error text with every
// credential value of the request headers replaced by [redacted], and the URL's
// query and user info (a hand-written URL may carry a token there) dropped.
// It is pure, so the redaction is pinned by tests.
func Describe(err error, rawURL string, headers http.Header) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if safe := redactedURL(rawURL); safe != rawURL && rawURL != "" {
		text = strings.ReplaceAll(text, rawURL, safe)
	}
	for name, values := range headers {
		if !sensitiveHeader(name) {
			continue
		}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				text = strings.ReplaceAll(text, value, "[redacted]")
			}
		}
	}
	return text
}

// redactedURL keeps scheme, host and path.
func redactedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}
