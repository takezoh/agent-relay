package main

import (
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/takezoh/agent-relay/daemon/internal/mcpbridge"
)

const handoffEndpoint = "https://<relay-host>/device/handoff/mcp"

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
	return relayMCPStdio(os.Stdin, os.Stdout, &mcp.StreamableClientTransport{
		Endpoint:             handoffEndpoint,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: handoffTransport{clientID: clientID, clientSecret: clientSecret},
		},
	}, func(value string) string { return redactSecret(redactID(value)) })
}

type handoffTransport struct {
	clientID     string
	clientSecret string
}

func (t handoffTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.String() != handoffEndpoint {
		return nil, errors.New("refused to send the Handoff Service Token to a different endpoint")
	}
	request = request.Clone(request.Context())
	request.Header.Set("CF-Access-Client-Id", t.clientID)
	request.Header.Set("CF-Access-Client-Secret", t.clientSecret)
	return http.DefaultTransport.RoundTrip(request)
}
