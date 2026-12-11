package main

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestDeliveryPinsAddressAndPreservesHostname(t *testing.T) {
	const hostname = "callbacks.example.com"
	const body = `{"type":"verification","challenge":"literal"}`
	var received int
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received++
		if r.TLS.ServerName != hostname || r.Host != hostname {
			t.Errorf("callback SNI/host = %q/%q", r.TLS.ServerName, r.Host)
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/callback", http.StatusFound)
			return
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil || string(payload) != body || r.Header.Get("webhook-signature") != "v1,signature" {
			t.Errorf("unexpected callback body or signature: %q, %v", payload, err)
		}
		_, _ = io.WriteString(w, `{"challenge":"literal"}`)
	}))
	defer upstream.Close()
	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	var dns []netip.Addr
	dials := 0
	handler := egress{
		authHash: sha256.Sum256([]byte("Bearer local")),
		hosts:    map[string]bool{hostname: true},
		roots:    roots,
		resolve: func(_ context.Context, _, name string) ([]netip.Addr, error) {
			if name != hostname {
				t.Errorf("looked up %q", name)
			}
			return dns, nil
		},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			dials++
			if address != "8.8.8.8:443" {
				t.Errorf("dialed unpinned address %q", address)
			}
			return new(net.Dialer).DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	}
	request := func(url, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		payload, err := json.Marshal(delivery{URL: url, Body: body, Headers: map[string]string{
			"webhook-id": "msg_verification_1", "webhook-timestamp": "1",
			"webhook-signature": "v1,signature", "X-MCP-Subscription-Id": "sub_1",
		}})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/deliver", strings.NewReader(string(payload)))
		r.Header.Set("Authorization", bearer)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	dns = []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("::ffff:127.0.0.1")}
	if got := request("https://"+hostname+"/callback", "Bearer local"); got.Code != http.StatusBadRequest || dials != 0 {
		t.Fatalf("mixed public/local DNS was not blocked: %d, %d dials", got.Code, dials)
	}
	dns = dns[:1]
	if got := request("https://"+hostname+"/callback", "Bearer wrong"); got.Code != http.StatusUnauthorized || dials != 0 {
		t.Fatalf("wrong bearer was not blocked: %d, %d dials", got.Code, dials)
	}
	if got := request("https://unlisted.example.com/callback", "Bearer local"); got.Code != http.StatusBadRequest || dials != 0 {
		t.Fatalf("unlisted destination was not blocked: %d, %d dials", got.Code, dials)
	}
	if got := request("https://"+hostname+"/callback", "Bearer local"); got.Code != 200 ||
		got.Header().Get("X-Dots-Callback-Status") != "200" || got.Body.String() != `{"challenge":"literal"}` {
		t.Fatalf("verification returned %d %v %s", got.Code, got.Header(), got.Body)
	}
	if got := request("https://"+hostname+"/redirect", "Bearer local"); got.Code != 200 ||
		got.Header().Get("X-Dots-Callback-Status") != "302" || received != 2 || dials != 2 {
		t.Fatalf("redirect returned %d %v (%d requests, %d dials)", got.Code, got.Header(), received, dials)
	}
}
