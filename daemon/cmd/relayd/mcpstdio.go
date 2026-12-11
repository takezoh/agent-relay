package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/mcpbridge"
)

// mcpStdioCommand is `relayd mcp-stdio --url <Local MCP endpoint>`: an MCP
// server on stdio that relays every message to the daemon's Local MCP server.
// The daemon registers it, instead of the URL, with the bots of an executor
// whose Orca refuses a plain-http URL that is not on localhost (a sandbox VM's
// bots reach the daemon as host.docker.internal; see package mcpbridge).
//
// The daemon registers it as `AGENT_RELAY_MCP_TOKEN=<token> <relayd> mcp-stdio
// --url http://<host>:<port>/mcp --token-sha256 <fingerprint>`
// (orca.StdioToolSource): the token is in the environment, which Orca never
// shows, and the fingerprint must match it. A registration from before that,
// with the token in the URL's path, still works.
//
// It never prints the token: errors name the endpoint as /t/<token>/mcp.
func mcpStdioCommand(args []string) error {
	return runMCPStdio(args, os.Getenv(orca.StdioTokenEnv), os.Stdin, os.Stdout, os.Stderr)
}

func runMCPStdio(args []string, envToken string, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp-stdio", flag.ContinueOnError)
	fs.SetOutput(stderr)
	endpoint := fs.String("url", "", "the Local MCP endpoint, http://<host>:<port>/mcp with the token in "+orca.StdioTokenEnv+
		" (or http://<host>:<port>/t/<token>/mcp)")
	fingerprint := fs.String("token-sha256", "", "orca.TokenFingerprint of the token in "+orca.StdioTokenEnv)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("mcp-stdio takes no arguments, got %q", fs.Args())
	}
	u, token, err := stdioEndpoint(*endpoint, envToken, *fingerprint)
	if err != nil {
		return err
	}
	redact := mcpbridge.Redactor(token)
	return relayMCPStdio(stdin, stdout, &mcp.StreamableClientTransport{
		Endpoint:             u.String(),
		DisableStandaloneSSE: true,
	}, redact)
}

func relayMCPStdio(stdin io.ReadCloser, stdout io.WriteCloser, transport *mcp.StreamableClientTransport, redact func(string) string) error {
	ctx, stop := signalContext()
	defer stop()

	client, err := (&mcp.IOTransport{Reader: stdin, Writer: stdout}).Connect(ctx)
	if err != nil {
		return fmt.Errorf("mcp-stdio: stdio: %s", redact(err.Error()))
	}
	server, err := transport.Connect(ctx)
	if err != nil {
		_ = client.Close()
		return fmt.Errorf("mcp-stdio: %s", redact(err.Error()))
	}
	if err := mcpbridge.Relay(ctx, client, server, redact); err != nil {
		return fmt.Errorf("mcp-stdio: %s", redact(err.Error()))
	}
	return nil
}

// stdioEndpoint resolves the bot's endpoint and token from mcp-stdio's inputs.
// It is pure. The token comes from the URL's path, or from the environment for
// a URL ending in /mcp; the fingerprint, when given, must match the token, which
// catches a registration whose environment and arguments disagree before it
// shows up as 401 answers. No error holds the token.
func stdioEndpoint(raw, envToken, fingerprint string) (*url.URL, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", errors.New("mcp-stdio: --url is not a URL")
	}
	token, ok := mcpbridge.TokenPath(u)
	if !ok {
		envToken = strings.TrimSpace(envToken)
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "/mcp" {
			return nil, "", errors.New("mcp-stdio: --url must be http(s)://<host>:<port>/mcp (token in " + orca.StdioTokenEnv + ") or http(s)://<host>:<port>/t/<token>/mcp")
		}
		if envToken == "" {
			return nil, "", errors.New("mcp-stdio: " + orca.StdioTokenEnv + " is not set; the daemon registers the tool with the bot's token in it")
		}
		token = envToken
		u = &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/t/" + token + "/mcp"}
	}
	if fingerprint != "" && fingerprint != orca.TokenFingerprint(token) {
		return nil, "", errors.New("mcp-stdio: the token does not match --token-sha256; the daemon replaces the registration at its next bot snapshot")
	}
	return u, token, nil
}
