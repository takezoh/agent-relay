// Package fake is an in-memory T3 MCP server (httptest) for the T3 device's
// tests: the MCP handshake, bearer tokens, tools/list and tools/call, with
// T3's clientRequestId recognising a repeated launch.
package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// protocolVersion is the MCP revision the fake agrees to: not the one the
// client asks for, so a client that ignores the answer is caught.
const protocolVersion = "2025-03-26"

// Call is one tools/call the server received.
type Call struct {
	Name      string
	Arguments map[string]any
}

// Server is the fake T3.
type Server struct {
	*httptest.Server

	mu       sync.Mutex
	tokens   map[string]bool
	tools    []json.RawMessage
	calls    []Call
	launched map[string]string
	// initialized holds the MCP sessions that sent notifications/initialized.
	initialized map[string]bool
	threads     int
	sessions    int
	closed      int
	sse         bool
	delay       time.Duration
}

// New starts a server that accepts token and lists tools (MCP definitions).
func New(token string, tools []json.RawMessage) *Server {
	s := &Server{tokens: map[string]bool{token: true}, tools: tools, launched: map[string]string{}, initialized: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Definition is a minimal MCP tool definition named name.
func Definition(name string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"name":%q,"description":"%s on T3","inputSchema":{"type":"object"}}`, name, name))
}

// Accept adds a token the server accepts; Refuse removes one.
func (s *Server) Accept(token string) { s.mu.Lock(); s.tokens[token] = true; s.mu.Unlock() }

// Refuse makes the server answer 401 for token.
func (s *Server) Refuse(token string) { s.mu.Lock(); delete(s.tokens, token); s.mu.Unlock() }

// UseEventStream answers requests as text/event-stream.
func (s *Server) UseEventStream() { s.mu.Lock(); s.sse = true; s.mu.Unlock() }

// Delay makes every tools/call wait d before answering.
func (s *Server) Delay(d time.Duration) { s.mu.Lock(); s.delay = d; s.mu.Unlock() }

// Calls is every tools/call received.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Threads is how many threads t3_thread_launch created.
func (s *Server) Threads() int { s.mu.Lock(); defer s.mu.Unlock(); return s.threads }

// Sessions is how many MCP sessions were opened and how many were closed.
func (s *Server) Sessions() (opened, closed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions, s.closed
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	ok := s.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodDelete {
		s.mu.Lock()
		s.closed++
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	session := r.Header.Get("Mcp-Session-Id")
	if len(msg.ID) == 0 {
		if msg.Method == "notifications/initialized" {
			s.mu.Lock()
			s.initialized[session] = true
			s.mu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if msg.Method != "initialize" {
		s.mu.Lock()
		ready := s.initialized[session]
		s.mu.Unlock()
		if !ready || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
			http.Error(w, "session not initialized, or wrong MCP-Protocol-Version", http.StatusBadRequest)
			return
		}
	}
	result, rpcErr := s.answer(msg.Method, msg.Params)
	if msg.Method == "initialize" {
		s.mu.Lock()
		s.sessions++
		w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", s.sessions))
		s.mu.Unlock()
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if rpcErr != nil {
		reply["error"] = rpcErr
	} else {
		reply["result"] = result
	}
	body, _ := json.Marshal(reply)
	s.mu.Lock()
	sse := s.sse
	s.mu.Unlock()
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (s *Server) answer(method string, params json.RawMessage) (any, map[string]any) {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "T3 Code", "version": "test"}}, nil
	case "tools/list":
		s.mu.Lock()
		defer s.mu.Unlock()
		return map[string]any{"tools": s.tools}, nil
	case "tools/call":
		var call struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(params, &call)
		s.mu.Lock()
		s.calls = append(s.calls, Call{Name: call.Name, Arguments: call.Arguments})
		delay := s.delay
		s.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		return s.run(call.Name, call.Arguments)
	}
	return nil, map[string]any{"code": -32601, "message": "method not found"}
}

func (s *Server) run(name string, args map[string]any) (any, map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case "t3_thread_launch":
		if _, ok := args["title"].(string); !ok {
			return nil, map[string]any{"code": -32602, "message": "title is required"}
		}
		key, _ := args["clientRequestId"].(string)
		id, seen := s.launched[key]
		if !seen || key == "" {
			s.threads++
			id = fmt.Sprintf("thread-%d", s.threads)
			if key != "" {
				s.launched[key] = id
			}
		}
		return toolResult(map[string]any{"threadId": id}, false), nil
	case "t3_thread_read":
		if args["threadId"] == "missing" {
			return toolResult(map[string]any{"error": "thread_not_found"}, true), nil
		}
		return toolResult(map[string]any{"threadId": args["threadId"], "runtimeMode": "approval-required"}, false), nil
	}
	return toolResult(map[string]any{"tool": name}, false), nil
}

func toolResult(structured map[string]any, isError bool) map[string]any {
	text, _ := json.Marshal(structured)
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(text)}},
		"structuredContent": structured,
		"isError":           isError,
	}
}
