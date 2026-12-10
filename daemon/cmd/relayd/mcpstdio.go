package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/mcpbridge"
)

// mcpStdioCommand is `relayd mcp-stdio --url <Local MCP endpoint>`: an MCP
// server on stdio that relays every message to the daemon's Local MCP server.
// The daemon registers it, instead of the URL, with the bots of an executor
// whose Orca refuses a plain-http URL that is not on localhost (a sandbox VM's
// bots reach the daemon as host.docker.internal; see package mcpbridge).
//
// It never prints the token: errors name the endpoint as /t/<token>/mcp.
func mcpStdioCommand(args []string) error {
	return runMCPStdio(args, os.Stdin, os.Stdout, os.Stderr)
}

func runMCPStdio(args []string, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp-stdio", flag.ContinueOnError)
	fs.SetOutput(stderr)
	endpoint := fs.String("url", "", "the bot's Local MCP endpoint, http://<host>:<port>/t/<token>/mcp")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("mcp-stdio takes no arguments, got %q", fs.Args())
	}
	u, err := url.Parse(*endpoint)
	if err != nil {
		return errors.New("mcp-stdio: --url is not a URL")
	}
	token, ok := mcpbridge.TokenPath(u)
	if !ok {
		return errors.New("mcp-stdio: --url must be http(s)://<host>:<port>/t/<token>/mcp")
	}
	redact := mcpbridge.Redactor(token)

	ctx, stop := signalContext()
	defer stop()

	client, err := (&mcp.IOTransport{Reader: stdin, Writer: stdout}).Connect(ctx)
	if err != nil {
		return fmt.Errorf("mcp-stdio: stdio: %s", redact(err.Error()))
	}
	server, err := (&mcp.StreamableClientTransport{
		Endpoint: u.String(),
		// The Local MCP server is stateless and sends nothing unasked, so there
		// is no stream to hold open; every answer comes back on its POST.
		DisableStandaloneSSE: true,
	}).Connect(ctx)
	if err != nil {
		_ = client.Close()
		return fmt.Errorf("mcp-stdio: %s", redact(err.Error()))
	}
	if err := mcpbridge.Relay(ctx, client, server, redact); err != nil {
		return fmt.Errorf("mcp-stdio: %s", redact(err.Error()))
	}
	return nil
}
