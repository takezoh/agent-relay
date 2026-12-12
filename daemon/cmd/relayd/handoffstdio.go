package main

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/takezoh/agent-relay/daemon/internal/mcpbridge"
)

// handoffEndpoint is the ToolSmith connector's endpoint. It is never a literal
// in the repository: set AGENT_RELAY_HANDOFF_ENDPOINT, or derive it from the
// daemon's own router URL (wss://<host>/device/ws).
func handoffEndpoint() (string, error) {
	if value := strings.TrimSpace(os.Getenv("AGENT_RELAY_HANDOFF_ENDPOINT")); value != "" {
		return value, nil
	}
	raw := strings.TrimSpace(os.Getenv("AGENT_RELAY_WS_URL"))
	if raw == "" {
		return "", errors.New("set AGENT_RELAY_HANDOFF_ENDPOINT or AGENT_RELAY_WS_URL")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "wss" && parsed.Scheme != "ws") {
		return "", errors.New("AGENT_RELAY_WS_URL must be a ws or wss URL")
	}
	if parsed.Scheme == "wss" {
		parsed.Scheme = "https"
	} else {
		parsed.Scheme = "http"
	}
	parsed.Path = "/device/handoff/mcp"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func handoffStdioCommand(args []string) error {
	if len(args) != 0 {
		return errors.New("handoff-stdio takes no arguments")
	}
	clientID := os.Getenv("AGENT_RELAY_HANDOFF_CLIENT_ID")
	clientSecret := os.Getenv("AGENT_RELAY_HANDOFF_CLIENT_SECRET")
	if clientID == "" || clientSecret == "" {
		return errors.New("the dedicated Handoff Service Token is missing")
	}
	redactID := mcpbridge.Redactor(clientID)
	redactSecret := mcpbridge.Redactor(clientSecret)
	endpoint, err := handoffEndpoint()
	if err != nil {
		return err
	}
	return relayMCPStdio(os.Stdin, os.Stdout, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: handoffTransport{endpoint: endpoint, clientID: clientID, clientSecret: clientSecret},
		},
	}, func(value string) string { return redactSecret(redactID(value)) })
}

type handoffTransport struct {
	endpoint     string
	clientID     string
	clientSecret string
}

func (t handoffTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.String() != t.endpoint {
		return nil, errors.New("refused to send the Handoff Service Token to a different endpoint")
	}
	request = request.Clone(request.Context())
	request.Header.Set("CF-Access-Client-Id", t.clientID)
	request.Header.Set("CF-Access-Client-Secret", t.clientSecret)
	return http.DefaultTransport.RoundTrip(request)
}
