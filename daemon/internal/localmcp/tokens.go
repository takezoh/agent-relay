package localmcp

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Tokens maps each bot (Agent) to its own Local MCP token. The token is in the
// URL registered with that bot (`/t/<token>/mcp`), so a tool call identifies
// the Agent that made it: that is how the daemon attributes a send to the right
// bot. It is a label between bots on one computer, not isolation between them.
//
// Tokens are kept in a file (mode 0600) so a restart keeps every bot's URL, and
// with it the registration in Orca.
//
// A token is in one of three states:
//   - unknown: not a bot of the current snapshot; it does not resolve at all;
//   - admitted: a bot of the current snapshot whose registration is not done
//     yet; it resolves for the MCP handshake, because Orca's `bot tools add`
//     probes the URL with an `initialize` before it saves the tool, and an
//     answer of 401 there makes Orca refuse the tool as "This app isn't
//     supported yet";
//   - declared: an Agent declared to the router; only these may call a tool.
//
// A bot that left the snapshot is unknown again until it comes back.
type Tokens struct {
	mu       sync.Mutex
	path     string
	byAgent  map[string]string
	admitted map[string]bool
	active   map[string]bool
}

type tokenFile struct {
	Version int               `json:"version"`
	Agents  map[string]string `json:"agents"`
}

// OpenTokens loads the token file at path (created on first write). An empty
// path keeps the tokens in memory only.
func OpenTokens(path string) (*Tokens, error) {
	t := &Tokens{path: path, byAgent: map[string]string{}, admitted: map[string]bool{}, active: map[string]bool{}}
	if path == "" {
		return t, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return t, nil
		}
		return nil, fmt.Errorf("agent tokens %s: %w", path, err)
	}
	var doc tokenFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("agent tokens %s: %w", path, err)
	}
	for agentID, token := range doc.Agents {
		if agentID != "" && token != "" {
			t.byAgent[agentID] = token
		}
	}
	return t, nil
}

// NewToken generates a 256-bit token.
func NewToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("local MCP token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Ensure gives every agent a token (keeping existing ones) and saves the file
// when one was added.
func (t *Tokens) Ensure(agentIDs []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	added := false
	for _, agentID := range agentIDs {
		if agentID == "" || t.byAgent[agentID] != "" {
			continue
		}
		token, err := NewToken()
		if err != nil {
			return err
		}
		t.byAgent[agentID] = token
		added = true
	}
	if !added {
		return nil
	}
	return t.saveLocked()
}

// Admit makes exactly these agents (the bots of the current snapshot) able to
// complete the MCP handshake, declared or not. Declared agents always can.
func (t *Tokens) Admit(agentIDs []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.admitted = make(map[string]bool, len(agentIDs))
	for _, agentID := range agentIDs {
		t.admitted[agentID] = true
	}
}

// Declared reports whether the agent is declared now, so it may call a tool.
func (t *Tokens) Declared(agentID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[agentID]
}

// SetActive makes exactly these agents declared.
func (t *Tokens) SetActive(agentIDs []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active = make(map[string]bool, len(agentIDs))
	for _, agentID := range agentIDs {
		t.active[agentID] = true
	}
}

// Token is the agent's token, active or not.
func (t *Tokens) Token(agentID string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	token, ok := t.byAgent[agentID]
	return token, ok
}

// Lookup resolves a presented token to a declared agent.
func (t *Tokens) Lookup(candidate string) (string, bool) {
	agentID, declared, ok := t.Resolve(candidate)
	if !ok || !declared {
		return "", false
	}
	return agentID, true
}

// Resolve resolves a presented token to an admitted or declared agent, and says
// whether it is declared. Every stored token is compared in constant time, so a
// wrong token leaks no timing hint.
func (t *Tokens) Resolve(candidate string) (agentID string, declared bool, ok bool) {
	if candidate == "" {
		return "", false, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	found := ""
	for id, token := range t.byAgent {
		if len(token) == len(candidate) && subtle.ConstantTimeCompare([]byte(token), []byte(candidate)) == 1 {
			found = id
		}
	}
	if found == "" || (!t.active[found] && !t.admitted[found]) {
		return "", false, false
	}
	return found, t.active[found], true
}

func (t *Tokens) saveLocked() error {
	if t.path == "" {
		return nil
	}
	raw, err := json.Marshal(tokenFile{Version: 1, Agents: t.byAgent})
	if err != nil {
		return fmt.Errorf("agent tokens encode: %w", err)
	}
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("agent tokens dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".agent-tokens-*")
	if err != nil {
		return fmt.Errorf("agent tokens temp: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("agent tokens permissions: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("agent tokens write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("agent tokens close: %w", err)
	}
	if err := os.Rename(name, t.path); err != nil {
		return fmt.Errorf("agent tokens rename: %w", err)
	}
	return nil
}
