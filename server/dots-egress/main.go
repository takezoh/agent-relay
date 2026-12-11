// Dots egress pins a public DNS answer for the lifetime of each webhook request.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxBody = 256 * 1024

var dnsName = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
var localName = regexp.MustCompile(`(?:^|\.)(?:localhost|local|internal|test|invalid|example|onion|arpa)$`)
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}
var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

type delivery struct {
	URL     string            `json:"url"`
	Body    string            `json:"body"`
	Headers map[string]string `json:"headers"`
}

type egress struct {
	authHash [sha256.Size]byte
	hosts    map[string]bool
	resolve  func(context.Context, string, string) ([]netip.Addr, error)
	dial     func(context.Context, string, string) (net.Conn, error)
	roots    *x509.CertPool
}

func (e egress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/deliver" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(actual[:], e.authHash[:]) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var input delivery
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*maxBody+8192))
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
		len(input.Body) > maxBody || !json.Valid([]byte(input.Body)) {
		http.Error(w, "Invalid delivery", http.StatusBadRequest)
		return
	}
	target, err := url.Parse(input.URL)
	if err != nil || target.Scheme != "https" || target.User != nil || target.Fragment != "" ||
		!e.hosts[target.Host] || !dnsName.MatchString(target.Host) || localName.MatchString(target.Host) {
		http.Error(w, "Destination rejected", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	addresses, err := e.resolve(ctx, "ip", target.Host)
	if err != nil || len(addresses) == 0 {
		http.Error(w, "Destination resolution failed", http.StatusBadGateway)
		return
	}
	for _, ip := range addresses {
		if !publicIP(ip) {
			http.Error(w, "Destination rejected", http.StatusBadRequest)
			return
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(input.Body))
	if err != nil {
		http.Error(w, "Invalid callback URL", http.StatusBadRequest)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for _, name := range []string{"webhook-id", "webhook-timestamp", "webhook-signature", "X-MCP-Subscription-Id"} {
		value := input.Headers[name]
		if value == "" || len(value) > 512 || strings.ContainsAny(value, "\r\n") {
			http.Error(w, "Invalid webhook header", http.StatusBadRequest)
			return
		}
		req.Header.Set(name, value)
	}
	transport := &http.Transport{
		TLSClientConfig:        &tls.Config{RootCAs: e.roots, MinVersion: tls.VersionTLS12},
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 * 1024,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var last error
			for _, address := range addresses {
				attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
				conn, err := e.dial(attempt, network, net.JoinHostPort(address.Unmap().String(), "443"))
				cancel()
				if err == nil {
					return conn, nil
				}
				last = err
			}
			return nil, last
		},
	}
	// RoundTrip never follows redirects. The transport uses the URL hostname for
	// TLS certificate verification and SNI while DialContext uses the pinned IP.
	response, err := transport.RoundTrip(req)
	if err != nil {
		http.Error(w, "Callback unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	var reply []byte
	if response.StatusCode >= 200 && response.StatusCode < 300 &&
		strings.HasPrefix(input.Headers["webhook-id"], "msg_verification_") {
		reply, err = io.ReadAll(io.LimitReader(response.Body, 1025))
		if err != nil || len(reply) > 1024 {
			http.Error(w, "Invalid callback response", http.StatusBadGateway)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Dots-Callback-Status", strconv.Itoa(response.StatusCode))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(reply)
}

func main() {
	token := os.Getenv("DOTS_EGRESS_TOKEN")
	if len(token) < 32 {
		log.Fatal("DOTS_EGRESS_TOKEN must be at least 32 characters")
	}
	handler := egress{
		authHash: sha256.Sum256([]byte("Bearer " + token)),
		hosts:    make(map[string]bool),
		resolve:  net.DefaultResolver.LookupNetIP,
		dial:     new(net.Dialer).DialContext,
	}
	for _, raw := range strings.Split(os.Getenv("DOTS_CALLBACK_HOSTS"), ",") {
		host := strings.ToLower(strings.TrimSpace(raw))
		if !dnsName.MatchString(host) || localName.MatchString(host) {
			log.Fatal("DOTS_CALLBACK_HOSTS must contain public DNS hostnames")
		}
		handler.hosts[host] = true
	}
	address := os.Getenv("DOTS_EGRESS_LISTEN")
	if address == "" {
		address = "127.0.0.1:8788"
	}
	server := &http.Server{
		Addr: address, Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, MaxHeaderBytes: 16 * 1024,
	}
	log.Fatal(server.ListenAndServe())
}
