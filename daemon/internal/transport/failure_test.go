package transport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

func TestBodySnippetReducesHTMLToItsTitle(t *testing.T) {
	page := []byte("<!DOCTYPE html><html><head><title>Error ・ Cloudflare Access</title></head><body>long</body></html>")
	if got := BodySnippet(page); got != "Error ・ Cloudflare Access" {
		t.Fatalf("BodySnippet = %q", got)
	}
}

func TestBodySnippetIsOneShortLine(t *testing.T) {
	got := BodySnippet([]byte("{\"ok\":false,\n\t\"error\":\x01 \"not_found\"}\r\n"))
	if got != `{"ok":false, "error": "not_found"}` {
		t.Fatalf("BodySnippet = %q", got)
	}
	long := BodySnippet([]byte(strings.Repeat("x", 1000)))
	if n := len([]rune(long)); n != MaxBodySnippet+1 || !strings.HasSuffix(long, "…") {
		t.Fatalf("long snippet has %d runes: %q", n, long)
	}
	if BodySnippet(nil) != "" {
		t.Fatal("an empty body must give an empty snippet")
	}
}

func TestStatusErrorNamesStatusRayAndBody(t *testing.T) {
	err := &StatusError{Code: 404, Ray: "a67df23e7fc3d795-NRT", Body: "No route for /ws/device."}
	want := "handshake returned HTTP 404 (cf-ray a67df23e7fc3d795-NRT): No route for /ws/device."
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if (&StatusError{Code: 502}).Error() != "handshake returned HTTP 502" {
		t.Fatal("a bare status must render without empty parts")
	}
}

func TestDescribeRedactsCredentialsAndURLQuery(t *testing.T) {
	headers := http.Header{}
	headers.Set("CF-Access-Client-Id", "client-123.access")
	headers.Set("CF-Access-Client-Secret", "s3cr3t-value")
	headers.Set("X-Relay-Host", "dev")
	rawURL := "wss://relay.example/device/ws?token=abc"
	err := fmt.Errorf("dial: failed to send handshake request: Get %q: echo client-123.access s3cr3t-value", rawURL)

	got := Describe(err, rawURL, headers)
	for _, secret := range []string{"client-123.access", "s3cr3t-value", "token=abc"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Describe leaked %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "wss://relay.example/device/ws") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("Describe = %q", got)
	}
	// The dialer reports the request URL, rewritten to https and with user info.
	rewritten := errors.New(`Get "https://user:pw-1234@relay.example/device/ws?token=tok-5678#x": EOF; token tok-5678 again`)
	got = Describe(rewritten, "wss://user:pw-1234@relay.example/device/ws?token=tok-5678", headers)
	for _, secret := range []string{"pw-1234", "tok-5678"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Describe leaked %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, `"https://relay.example/device/ws"`) {
		t.Fatalf("Describe = %q", got)
	}
	// Encoded user info: the long encoded form and its parts are all secrets.
	userinfo := Describe(errors.New("auth us%40er:p%2Fw-0000 then p%2Fw-0000"), "wss://us%40er:p%2Fw-0000@relay.example/device/ws", headers)
	if strings.Contains(userinfo, "0000") || strings.Contains(userinfo, "us%40er") {
		t.Fatalf("Describe leaked user info: %s", userinfo)
	}
	// A value in its percent-encoded form, outside any URL.
	encoded := Describe(errors.New("bad token tok%2F9999 seen"), "wss://relay.example/device/ws?token=tok%2F9999", headers)
	if strings.Contains(encoded, "9999") {
		t.Fatalf("Describe leaked the encoded value: %s", encoded)
	}
	if Describe(nil, rawURL, headers) != "" {
		t.Fatal("no error, no description")
	}
}

// The real dialer turns every HTTP answer into a StatusError (a 404 used to be
// a bare `dial_failed`), with the cf-ray header and the body snippet.
func TestDefaultDialerReportsAnyHTTPAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cf-Ray", "ray-1-NRT")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"not_found","message":"No route for /ws/device."}}`))
	}))
	defer srv.Close()

	_, err := DefaultDialer(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/device", http.Header{})
	var status *StatusError
	if !errors.As(err, &status) {
		t.Fatalf("want a StatusError, got %v", err)
	}
	if status.Code != 404 || status.Ray != "ray-1-NRT" || !strings.Contains(status.Body, "No route for /ws/device.") {
		t.Fatalf("StatusError = %+v", status)
	}
	if got := ReasonCode(&stageError{stage: "dial", err: err}); got != "handshake_http_404" {
		t.Fatalf("ReasonCode = %q, want handshake_http_404", got)
	}
}

// Every failed attempt is logged with its detail, not only a reason code.
func TestRunLogsTheDialFailureDetail(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	headers := http.Header{}
	headers.Set("CF-Access-Client-Secret", "s3cr3t-value")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	client, err := New(Options{
		URL:     "wss://relay.example/device/ws",
		Headers: headers,
		Hello:   func(context.Context) (contract.Hello, error) { return testHello(), nil },
		Dial: func(context.Context, string, http.Header) (Conn, error) {
			attempts++
			if attempts >= 2 {
				cancel()
			}
			return nil, errors.New("proxyconnect tcp: dial tcp 10.0.0.1:3128: connect: connection refused (s3cr3t-value)")
		},
		BaseDelay: time.Millisecond,
		MaxDelay:  time.Millisecond,
		Log: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Run(ctx)

	mu.Lock()
	defer mu.Unlock()
	failed := 0
	for _, line := range lines {
		if strings.Contains(line, "s3cr3t-value") {
			t.Fatalf("a log line holds the secret: %s", line)
		}
		if strings.HasPrefix(line, "connection failed (reason=dial_failed): dial: proxyconnect tcp") {
			failed++
		}
	}
	if failed < 1 {
		t.Fatalf("no detailed failure line in %q", lines)
	}
}
