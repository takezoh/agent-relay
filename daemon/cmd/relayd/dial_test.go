package main

import (
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/config"
)

// The handshake carries the Service Token and the host name. Two daemons with the
// same token and different host names therefore arrive as two devices.
func TestDialHeadersCarryTheHostNameWithTheToken(t *testing.T) {
	cfg := config.Config{
		HostName: "linux-host",
		Token: config.Token{
			ClientID:     config.NewSecret("id.access"),
			ClientSecret: config.NewSecret("secret"),
		},
	}
	h := dialHeaders(cfg)
	if got := h.Get(config.HostHeader); got != "linux-host" {
		t.Fatalf("%s = %q", config.HostHeader, got)
	}
	if h.Get("CF-Access-Client-Id") != "id.access" || h.Get("CF-Access-Client-Secret") != "secret" {
		t.Fatalf("the Service Token headers are missing: %v", h)
	}
}

func TestDialHeadersOmitTheHostWhenThereIsNone(t *testing.T) {
	h := dialHeaders(config.Config{Token: config.Token{
		ClientID: config.NewSecret("id"), ClientSecret: config.NewSecret("s"),
	}})
	if _, ok := h["X-Relay-Host"]; ok {
		t.Fatalf("no host name must send no header: %v", h)
	}
}
