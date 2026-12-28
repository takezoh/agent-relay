// Package localmcp serves the Local MCP server that Orca bots call.
//
// It is HTTP (Streamable HTTP), not stdio: the daemon must own its lifetime
// (docs/design/verify-20261206-local-mcp.md).
//
// The server has no tool logic of its own. It serves the tools of
// protocol/tools.json and relays every call to the router as a `call`
// for the bot that made it; the router answers with the same result every
// other Agent gets. Boundaries enforced before any tool runs:
//   - the listener is loopback only (127.0.0.1 / ::1);
//   - every request carries one bot's token, in the `/t/<token>/` path prefix
//     registered with that bot (Orca's `bot tools add <url>` cannot set
//     headers) or as a Bearer token; the token names the calling Agent;
//   - a token of a bot that is only admitted (registration in progress) gets
//     the handshake and the tool list, and every tool call is refused until the
//     bot is declared (see Tokens).
package localmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/protocol"
)

// DefaultServerName is what the bot sees as the MCP namespace. It has no '-'
// because Orca normalises '-' to '_' in tool names.
const DefaultServerName = "agent_relay"

// LoopbackHost is the host a bot on this computer uses to reach the server.
const LoopbackHost = "127.0.0.1"

// MaxBodyBytes bounds one MCP request body.
const MaxBodyBytes = 1 << 20

// CallFunc runs one router operation for an Agent (host.Caller.Call).
type CallFunc func(ctx context.Context, agentID, op string, args json.RawMessage) (json.RawMessage, error)

// Options configures the server.
type Options struct {
	RouterURL string
	StateDir  string
	// Addr must be a loopback host:port.
	Addr string
	// Tokens maps each bot to its token; required.
	Tokens *Tokens
	// ServerName is the MCP implementation name (default agent_relay).
	ServerName string
	// Version is reported in the MCP handshake.
	Version string
	// HandoffAgentID exposes handoff tools only to this token-authenticated Agent.
	HandoffAgentID string
	// Log receives lifecycle events.
	Log func(format string, args ...any)
}

// Server is the loopback MCP server.
type Server struct {
	opts  Options
	tools []protocol.Tool
	http  *http.Server
	ln    net.Listener
	addr  string
	logf  func(string, ...any)

	mu      sync.RWMutex
	call    CallFunc
	servers map[string]*mcp.Server // per agent, built on first use
	hosts   map[string]string      // per agent, the host its endpoint names (URLFor)
}

// New validates the options and loads the tool definitions.
func New(opts Options) (*Server, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		opts.Addr = "127.0.0.1:8765"
	}
	host, _, err := net.SplitHostPort(opts.Addr)
	if err != nil {
		return nil, fmt.Errorf("local MCP address %q: %w", opts.Addr, err)
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("local MCP address %q is not loopback; the server must stay on 127.0.0.1", opts.Addr)
	}
	if opts.Tokens == nil {
		return nil, errors.New("local MCP server needs the agent tokens")
	}
	if opts.ServerName == "" {
		opts.ServerName = DefaultServerName
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tools, err := protocol.Tools()
	if err != nil {
		return nil, err
	}
	return &Server{opts: opts, tools: tools, logf: logf, servers: map[string]*mcp.Server{}, hosts: map[string]string{}}, nil
}

// SetCaller installs the router caller. Until it is set (the socket does not
// exist yet) every tool call answers that the relay is not connected.
func (s *Server) SetCaller(call CallFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call = call
}

// Addr is the listening address (after Listen) or the configured one.
func (s *Server) Addr() string {
	if s.addr != "" {
		return s.addr
	}
	return s.opts.Addr
}

// URLFor is the endpoint one bot registers: its token in the path, and the
// host its executor reaches this computer by (loopback, or the sandbox name).
// The server keeps that host for the bot's transfer URLs (transferOrigin).
func (s *Server) URLFor(host, agentID string) (string, bool) {
	token, ok := s.opts.Tokens.Token(agentID)
	if !ok {
		return "", false
	}
	s.mu.Lock()
	s.hosts[agentID] = host
	s.mu.Unlock()
	_, port, err := net.SplitHostPort(s.Addr())
	if err != nil {
		port = ""
	}
	return fmt.Sprintf("http://%s/t/%s/mcp", net.JoinHostPort(host, port), token), true
}

// serverFor is the MCP server for one Agent: the tools of protocol/tools.json,
// each relayed to the router for that Agent.
func (s *Server) serverFor(agentID string) *mcp.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	if server, ok := s.servers[agentID]; ok {
		return server
	}
	server := mcp.NewServer(&mcp.Implementation{Name: s.opts.ServerName, Version: s.opts.Version}, nil)
	for _, tool := range s.tools {
		op := tool.Name
		// The device delivers a notification that carries only the message id;
		// the bot reads that message by it. It never lists its own inbox (the
		// device reads it) and never sees the ops the device calls for itself.
		if op == "list_messages" || tool.DeviceOnly {
			continue
		}
		if protocol.IsHandoffTool(op) && agentID != s.opts.HandoffAgentID {
			continue
		}
		server.AddTool(&mcp.Tool{
			Name:        tool.Name,
			Title:       tool.Title,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// Checked per call: an admitted bot completes the handshake (Orca's
			// registration probe), but only a declared Agent acts on the router.
			if !s.opts.Tokens.Declared(agentID) {
				return errorResult(&contract.CallError{Code: "agent_not_declared",
					Message: "This bot is not declared to the relay yet (its tool registration has not finished); try again shortly.",
					Status:  403}), nil
			}
			return s.relay(ctx, agentID, op, req.Params.Arguments), nil
		})
	}
	s.servers[agentID] = server
	return server
}

func (s *Server) relay(ctx context.Context, agentID, op string, args json.RawMessage) *mcp.CallToolResult {
	s.mu.RLock()
	call := s.call
	s.mu.RUnlock()
	if call == nil {
		return errorResult(&contract.CallError{Code: "relay_not_connected", Message: "The daemon is not connected to the relay yet; try again shortly.", Status: 503})
	}
	result, err := call(ctx, agentID, op, args)
	if err != nil {
		var refused *contract.CallError
		if errors.As(err, &refused) {
			return errorResult(refused)
		}
		return errorResult(&contract.CallError{Code: "relay_unavailable", Message: err.Error(), Status: 503})
	}
	if op == "begin_transfer" || op == "transfer_status" || op == "list_attachments" {
		origin := s.transferOrigin(agentID)
		result = localURLs(result, origin)
		if op == "transfer_status" {
			result = s.withLocalDownload(result, args, agentID, origin)
		}
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(result)}},
		StructuredContent: result,
	}
}

func errorResult(err *contract.CallError) *mcp.CallToolResult {
	raw, _ := json.Marshal(map[string]any{"error": err})
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
		StructuredContent: json.RawMessage(raw),
	}
}

type agentKey struct{}

// Handler returns the authenticated HTTP handler. Tests use it directly.
func (s *Server) Handler() http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		agentID, _ := r.Context().Value(agentKey{}).(string)
		return s.serverFor(agentID)
	}, &mcp.StreamableHTTPOptions{
		// Stateless keeps the server from holding per-bot sessions.
		Stateless:      true,
		SessionTimeout: 30 * time.Minute,
		Logger:         slog.New(slog.DiscardHandler),
		// The SDK's DNS-rebinding guard refuses a loopback request whose
		// Host is not localhost. A sandbox VM's bridge reaches this server
		// as host.docker.internal, so the guard would refuse every VM bot.
		// serveAs has already resolved the bot's token by the time the SDK
		// sees a request, and a rebinding page cannot know that token, so
		// the token check is the protection here.
		DisableLocalhostProtection: true,
	})
	serveAs := func(w http.ResponseWriter, r *http.Request, token string) {
		agentID, _, ok := s.opts.Tokens.Resolve(token)
		if !ok {
			unauthorized(w)
			return
		}
		r2 := r.WithContext(context.WithValue(r.Context(), agentKey{}, agentID))
		r2.URL.Path = "/mcp"
		mcpHandler.ServeHTTP(w, r2)
	}
	mux := http.NewServeMux()
	// Token-in-path form, the URL registered with each bot.
	mux.Handle("/t/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, tail, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/t/"), "/")
		if !ok || tail != "mcp" {
			http.NotFound(w, r)
			return
		}
		serveAs(w, r, token)
	}))
	// Header form, for clients that can set Authorization.
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAs(w, r, bearer(r))
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackAddr(r.RemoteAddr) {
			http.Error(w, "the local MCP server only accepts loopback clients", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/files/") {
			s.localFile(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/cap/transfers/") {
			s.transferProxy(w, r)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		}
		mux.ServeHTTP(w, r)
	})
}

// Listen binds the loopback address.
func (s *Server) Listen() error {
	if s.ln != nil {
		return nil
	}
	ln, err := net.Listen("tcp", s.opts.Addr)
	if err != nil {
		return fmt.Errorf("local MCP listen %s: %w", s.opts.Addr, err)
	}
	s.ln = ln
	s.addr = ln.Addr().String()
	s.logf("local MCP listening on http://%s/t/<agent token>/mcp", s.addr)
	return nil
}

// Serve listens (if needed) and serves until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	if err := s.Listen(); err != nil {
		return err
	}
	s.http = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.http.Shutdown(shutdownCtx)
	}()
	if err := s.http.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Close stops the listener.
func (s *Server) Close() error {
	if s.http != nil {
		return s.http.Close()
	}
	if s.ln != nil {
		return s.ln.Close()
	}
	return nil
}

func bearer(r *http.Request) string {
	header := r.Header.Get("Authorization")
	scheme, value, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(value)
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("www-authenticate", `Bearer realm="agent-relay"`)
	http.Error(w, "agent token missing, wrong, or for a bot that is not declared", http.StatusUnauthorized)
}

func isLoopbackAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return isLoopbackHost(host)
}

func isLoopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
