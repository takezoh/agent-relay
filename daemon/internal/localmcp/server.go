// Package localmcp serves the Local MCP server that Orca bots call.
//
// It is HTTP (Streamable HTTP), not stdio: the verification in
// docs/design/verify-20261206-local-mcp.md showed that an stdio server started
// by Orca outlived `bot tools rm`, and the daemon must own its own lifetime
// (WSS client, heartbeat, reconnect).
//
// Three boundaries are enforced before any tool runs:
//   - the listener is loopback only (127.0.0.1 / ::1);
//   - every request must carry the loopback token generated at start-up, in the
//     Authorization header or in the `/t/<token>/` path prefix that is handed
//     to Orca (Orca's `bot tools add <url>` cannot set headers);
//   - `send_message(reply_to=...)` is accepted only for a message this daemon
//     dispatched.
package localmcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DefaultServerName is what the bot sees as the MCP namespace. It has no '-'
// because Orca normalises '-' to '_' in tool names.
const DefaultServerName = "agent_relay"

// LoopbackHost is the host a bot on this computer uses to reach the server.
const LoopbackHost = "127.0.0.1"

// DefaultToolName is the single tool the server exposes.
const DefaultToolName = "send_message"

// MaxBodyBytes bounds one MCP request body.
const MaxBodyBytes = 1 << 20

// Reply kinds the tool accepts. `answer` is the older spelling of `reply` and
// stays accepted as an alias; the record always stores a value from this list
// (contract: protocol/README).
const (
	ReplyKindReply    = "reply"
	ReplyKindProgress = "progress"
	ReplyKindError    = "error"
	// DefaultReplyKind is what an omitted kind means, as before: an answer.
	DefaultReplyKind = ReplyKindReply
)

var replyKinds = map[string]string{
	ReplyKindReply:    ReplyKindReply,
	ReplyKindProgress: ReplyKindProgress,
	ReplyKindError:    ReplyKindError,
	"answer":          ReplyKindReply, // alias for the pre-Step-8 value
}

// NormaliseKind maps an incoming `kind` to one of reply / progress / error. An
// empty value is the default; anything else is refused so a Bot cannot invent a
// label the Worker and the daemon do not agree on.
func NormaliseKind(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultReplyKind, nil
	}
	if kind, ok := replyKinds[raw]; ok {
		return kind, nil
	}
	return "", fmt.Errorf("kind %q is not one of reply, progress, error (answer is accepted as an alias of reply)", raw)
}

// ToolInput is the `send_message` arguments.
type ToolInput struct {
	// ReplyTo is the value the daemon put in the dispatched message. It is
	// matched against the daemon's dispatch records; anything else is refused.
	ReplyTo string `json:"reply_to" jsonschema:"the reply_to token from the message you received"`
	// Content is the answer body.
	Content string `json:"content" jsonschema:"the answer to send back"`
	// Kind labels the reply: reply (default), progress, or error. `answer` is
	// accepted as an alias of reply.
	Kind string `json:"kind,omitempty" jsonschema:"optional label: reply (default), progress, or error; answer is an alias of reply"`
}

// ToolOutput is the `send_message` result.
type ToolOutput struct {
	Accepted  bool   `json:"accepted"`
	MessageID string `json:"message_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	State     string `json:"state,omitempty"`
	Duplicate bool   `json:"duplicate,omitempty"`
}

// Accepted is the daemon's answer to a reply.
type Accepted struct {
	MessageID string
	RequestID string
	State     string
	Duplicate bool
}

// Options configures the server.
type Options struct {
	// Addr must be a loopback host:port.
	Addr string
	// Token is the loopback token; empty generates one.
	Token string
	// TokenPath, when set, receives {"token":...} with mode 0600.
	TokenPath string
	// ServerName is the MCP implementation name (default agent_relay).
	ServerName string
	// Version is reported in the MCP handshake.
	Version string
	// Accept records the reply; required.
	Accept func(ctx context.Context, replyTo, content, kind string) (Accepted, error)
	// Log receives lifecycle events.
	Log func(format string, args ...any)
}

// Server is the loopback MCP server.
type Server struct {
	opts   Options
	token  string
	mcp    *mcp.Server
	http   *http.Server
	ln     net.Listener
	addr   string
	logf   func(string, ...any)
	closed chan struct{}
}

// New validates the options and builds the MCP server and handler.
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
	if opts.Accept == nil {
		return nil, errors.New("local MCP server needs an Accept function")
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
	token := opts.Token
	if token == "" {
		token, err = NewToken()
		if err != nil {
			return nil, err
		}
	}

	s := &Server{opts: opts, token: token, logf: logf, closed: make(chan struct{})}
	s.mcp = mcp.NewServer(&mcp.Implementation{Name: opts.ServerName, Version: opts.Version}, nil)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: DefaultToolName,
		Description: "Reply to a message that Agent Relay delivered to this bot. " +
			"Use the exact reply_to token from the message; other values are refused. " +
			"Each distinct reply is its own message, so call this again with the same " +
			"reply_to for progress and for the final answer.",
	}, s.handleSend)
	return s, nil
}

// NewToken generates a 256-bit loopback token.
func NewToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("loopback token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Token is the loopback token in use.
func (s *Server) Token() string { return s.token }

// Addr is the listening address (after Listen) or the configured one.
func (s *Server) Addr() string {
	if s.addr != "" {
		return s.addr
	}
	return s.opts.Addr
}

// URL is the endpoint for a bot on this computer. The token is in the path
// because `orca bot tools add <url>` cannot add an Authorization header.
func (s *Server) URL() string {
	return s.URLFor(LoopbackHost)
}

// URLFor is the endpoint for a bot that reaches this server through host: the
// loopback name for a bot on this computer, or the sandbox name for a bot in a
// sandbox VM. The port and token are the same; only the host differs.
func (s *Server) URLFor(host string) string {
	_, port, err := net.SplitHostPort(s.Addr())
	if err != nil {
		port = ""
	}
	return fmt.Sprintf("http://%s/t/%s/mcp", net.JoinHostPort(host, port), s.token)
}

// redactedURL is the endpoint with the token replaced, for logs.
func (s *Server) redactedURL() string {
	return strings.Replace(s.URL(), "/t/"+s.token+"/", "/t/<token>/", 1)
}

// Handler returns the authenticated HTTP handler. Tests use it directly.
func (s *Server) Handler() http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp },
		&mcp.StreamableHTTPOptions{
			// Stateless keeps the server from holding per-bot sessions; SSE is
			// the response mode the V1 verification exercised with Orca.
			Stateless:      true,
			SessionTimeout: 30 * time.Minute,
			Logger:         slog.New(slog.DiscardHandler),
		})

	mux := http.NewServeMux()
	// Token-in-path form, for the URL registered with Orca.
	mux.Handle("/t/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/t/")
		token, tail, ok := strings.Cut(rest, "/")
		if !ok || !s.validToken(token) {
			unauthorized(w)
			return
		}
		if tail != "mcp" {
			http.NotFound(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/mcp"
		mcpHandler.ServeHTTP(w, r2)
	}))
	// Header form, for clients that can set Authorization.
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.validToken(bearer(r)) {
			unauthorized(w)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	mux.Handle("/healthz", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.validToken(bearer(r)) {
			unauthorized(w)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackAddr(r.RemoteAddr) {
			http.Error(w, "the local MCP server only accepts loopback clients", http.StatusForbidden)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		}
		mux.ServeHTTP(w, r)
	})
}

// Listen binds the loopback address and writes the token file.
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
	if err := s.writeTokenFile(); err != nil {
		ln.Close()
		s.ln = nil
		return err
	}
	s.logf("local MCP listening on %s (token in %s)", s.redactedURL(), s.opts.TokenPath)
	return nil
}

// Serve listens (if needed) and serves until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	if err := s.Listen(); err != nil {
		return err
	}
	s.http = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.http.Shutdown(shutdownCtx)
	}()
	if err := s.http.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	close(s.closed)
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

func (s *Server) handleSend(ctx context.Context, _ *mcp.CallToolRequest, in ToolInput) (*mcp.CallToolResult, ToolOutput, error) {
	replyTo := strings.TrimSpace(in.ReplyTo)
	content := strings.TrimSpace(in.Content)
	if replyTo == "" {
		return nil, ToolOutput{}, errors.New("reply_to is required; use the token from the message you received")
	}
	if content == "" {
		return nil, ToolOutput{}, errors.New("content is required")
	}
	kind, err := NormaliseKind(in.Kind)
	if err != nil {
		return nil, ToolOutput{}, err
	}
	if len(content) > 64<<10 {
		return nil, ToolOutput{}, fmt.Errorf("content is %d bytes; the limit is 65536", len(content))
	}
	accepted, err := s.opts.Accept(ctx, replyTo, content, kind)
	if err != nil {
		// Returning an error makes the SDK set isError and show the text to
		// the bot, which is what a refused reply_to needs.
		return nil, ToolOutput{}, fmt.Errorf("reply refused: %w", err)
	}
	out := ToolOutput{
		Accepted:  true,
		MessageID: accepted.MessageID,
		RequestID: accepted.RequestID,
		State:     accepted.State,
		Duplicate: accepted.Duplicate,
	}
	s.logf("reply accepted for %s (state=%s)", accepted.MessageID, accepted.State)
	return &mcp.CallToolResult{}, out, nil
}

func (s *Server) validToken(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || len(candidate) != len(s.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

func (s *Server) writeTokenFile() error {
	if s.opts.TokenPath == "" {
		return nil
	}
	dir := filepath.Dir(s.opts.TokenPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("token dir %s: %w", dir, err)
	}
	doc := struct {
		Token     string    `json:"token"`
		URL       string    `json:"url"`
		CreatedAt time.Time `json:"created_at"`
	}{Token: s.token, URL: s.URL(), CreatedAt: time.Now().UTC()}
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("token encode: %w", err)
	}
	if err := os.WriteFile(s.opts.TokenPath, raw, 0o600); err != nil {
		return fmt.Errorf("token file %s: %w", s.opts.TokenPath, err)
	}
	// WriteFile does not tighten an existing file's mode.
	if err := os.Chmod(s.opts.TokenPath, 0o600); err != nil {
		return fmt.Errorf("token file %s: %w", s.opts.TokenPath, err)
	}
	return nil
}

func bearer(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if header == "" {
		return ""
	}
	scheme, value, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(value)
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("www-authenticate", `Bearer realm="agent-relay"`)
	http.Error(w, "loopback token missing or wrong", http.StatusUnauthorized)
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
