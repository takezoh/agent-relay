package t3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// DefaultOrigin is where T3 listens when its runtime record says nothing.
const DefaultOrigin = "http://127.0.0.1:3773"

// mcpProtocolVersion is the MCP revision the client asks for.
const mcpProtocolVersion = "2025-06-18"

// errUnauthorized is T3 refusing the bearer token: the request did not run.
var errUnauthorized = errors.New("T3 refused the session (HTTP 401)")

// Direct is the T3 MCP client: one MCP session per call, over HTTP, with the
// bearer token Sessions holds. A token T3 refuses is replaced once and the
// call is made again; a 401 means T3 ran nothing.
type Direct struct {
	Origin   string
	Sessions *Sessions
	HTTP     *http.Client
}

// ListTools implements Port.
func (d *Direct) ListTools(ctx context.Context) ([]json.RawMessage, error) {
	var tools []json.RawMessage
	err := d.withSession(ctx, func(s *mcpSession) error {
		tools = nil
		var cursor string
		for {
			params := map[string]any{}
			if cursor != "" {
				params["cursor"] = cursor
			}
			var page struct {
				Tools      []json.RawMessage `json:"tools"`
				NextCursor string            `json:"nextCursor"`
			}
			if err := s.request(ctx, "tools/list", params, &page); err != nil {
				return err
			}
			tools = append(tools, page.Tools...)
			if page.NextCursor == "" || page.NextCursor == cursor {
				return nil
			}
			cursor = page.NextCursor
		}
	})
	return tools, err
}

// CallTool implements Port.
func (d *Direct) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	var result json.RawMessage
	err := d.withSession(ctx, func(s *mcpSession) error {
		return s.request(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &result)
	})
	return result, err
}

func (d *Direct) withSession(ctx context.Context, use func(*mcpSession) error) error {
	token, err := d.Sessions.Token(ctx, false)
	if err != nil {
		return err
	}
	err = d.run(ctx, token, use)
	if !errors.Is(err, errUnauthorized) {
		return err
	}
	if token, err = d.Sessions.Token(ctx, true); err != nil {
		return err
	}
	return d.run(ctx, token, use)
}

// loopbackClient talks to T3 on loopback, never through a proxy. One client,
// so a long-running relayd t3 reuses its connections.
var loopbackClient = &http.Client{Transport: &http.Transport{Proxy: nil}}

func (d *Direct) run(ctx context.Context, token string, use func(*mcpSession) error) error {
	client := d.HTTP
	if client == nil {
		client = loopbackClient
	}
	s := &mcpSession{endpoint: strings.TrimRight(d.Origin, "/") + "/mcp", token: token, client: client}
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := s.request(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "agent-relay", "version": "1"},
	}, &initialized); err != nil {
		return err
	}
	s.version = initialized.ProtocolVersion
	if s.version == "" {
		s.version = mcpProtocolVersion
	}
	defer s.close()
	if err := s.notify(ctx, "notifications/initialized"); err != nil {
		return err
	}
	return use(s)
}

// mcpSession is one MCP session over Streamable HTTP.
type mcpSession struct {
	endpoint string
	token    string
	client   *http.Client
	id       string
	version  string
	next     int
}

func (s *mcpSession) post(ctx context.Context, method string, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if s.id != "" {
		req.Header.Set("Mcp-Session-Id", s.id)
	}
	if s.version != "" {
		req.Header.Set("MCP-Protocol-Version", s.version)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("T3 MCP: %s", s.hide(err.Error()))
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, errUnauthorized
	}
	if resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		resp.Body.Close()
		return nil, fmt.Errorf("T3 MCP answered HTTP %d: %s", resp.StatusCode, s.hide(strings.TrimSpace(string(detail))))
	}
	return resp, nil
}

func (s *mcpSession) notify(ctx context.Context, method string) error {
	resp, err := s.post(ctx, http.MethodPost, map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// request sends one JSON-RPC request and decodes its result into out (nil
// discards it). An error answer is a *RPCError.
func (s *mcpSession) request(ctx context.Context, method string, params any, out any) error {
	s.next++
	id := s.next
	resp, err := s.post(ctx, http.MethodPost, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		s.id = sid
	}
	message, err := readMessage(resp, id)
	if err != nil {
		return fmt.Errorf("T3 MCP %s: %w", method, err)
	}
	if message.Error != nil {
		message.Error.Message = s.hide(message.Error.Message)
		return message.Error
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(message.Result, out); err != nil {
		return fmt.Errorf("T3 MCP %s: unreadable result: %w", method, err)
	}
	return nil
}

// close ends the MCP session (best effort).
func (s *mcpSession) close() {
	if s.id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Mcp-Session-Id", s.id)
	req.Header.Set("MCP-Protocol-Version", s.version)
	if resp, err := s.client.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func (s *mcpSession) hide(text string) string {
	if s.token == "" {
		return text
	}
	return strings.ReplaceAll(text, s.token, "[token]")
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

// readMessage finds the answer to request id in a JSON body or an event
// stream.
func readMessage(resp *http.Response, id int) (rpcMessage, error) {
	want, _ := json.Marshal(id)
	match := func(payload []byte) (rpcMessage, bool) {
		var m rpcMessage
		if json.Unmarshal(payload, &m) != nil || !bytes.Equal(bytes.TrimSpace(m.ID), want) {
			return rpcMessage{}, false
		}
		return m, true
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		if err != nil {
			return rpcMessage{}, err
		}
		if m, ok := match(body); ok {
			return m, nil
		}
		return rpcMessage{}, errors.New("no answer to the request")
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxBody)
	var data []byte
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:"))...)
			if len(data) > maxBody {
				return rpcMessage{}, errors.New("an event is larger than the answer limit")
			}
		case line == "":
			if m, ok := match(data); ok {
				return m, nil
			}
			data = nil
		}
	}
	if m, ok := match(data); ok {
		return m, nil
	}
	if err := scanner.Err(); err != nil {
		return rpcMessage{}, err
	}
	return rpcMessage{}, errors.New("the event stream ended without an answer")
}

// maxBody bounds one MCP answer (the router refuses a result over 256 KiB;
// T3's tools/list is larger).
const maxBody = 8 << 20

// ResolveOrigin reads T3's origin from <home>/userdata/server-runtime.json
// (what T3 itself writes), else DefaultOrigin. It must be loopback: the bearer
// token never leaves the computer.
func ResolveOrigin(home string) (string, error) {
	origin := DefaultOrigin
	if raw, err := os.ReadFile(filepath.Join(home, "userdata", "server-runtime.json")); err == nil {
		var record struct {
			Origin string `json:"origin"`
		}
		if json.Unmarshal(raw, &record) == nil && record.Origin != "" {
			origin = record.Origin
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return "", fmt.Errorf("T3 origin %q is not an http URL", origin)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("T3 origin %q is not loopback; the session token stays on this computer", origin)
	}
	return u.Scheme + "://" + u.Host, nil
}

// DefaultHome is T3's data directory: T3CODE_HOME, else ~/.t3.
func DefaultHome() string {
	if home := strings.TrimSpace(os.Getenv("T3CODE_HOME")); home != "" {
		return home
	}
	dir, err := os.UserHomeDir()
	if err != nil {
		return ".t3"
	}
	return filepath.Join(dir, ".t3")
}
