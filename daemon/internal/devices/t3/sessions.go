package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// The T3 session the device uses. The scopes are the whole of what a relay
// caller can do in T3: read and operate orchestration (threads and workflow
// runs), never settings, files, terminals or source control. T3's /mcp accepts
// only an mcp-client session.
var SessionScopes = []string{"orchestration:read", "orchestration:operate"}

const (
	sessionSubject = "mcp-client"
	sessionLabel   = "agent-relay"
	// SessionTTL is how long an issued session lives.
	SessionTTL = time.Hour
	// SessionMargin is how long before its expiry a session is replaced, so no
	// call (at most 120 seconds) starts on a token about to expire.
	SessionMargin = 10 * time.Minute
	// SessionFileName is the cached session in the state directory (mode 0600).
	SessionFileName = "t3-session.json"

	// defaultCloseTimeout bounds ending the MCP session after the answer is
	// in, so a slow DELETE cannot push the answer past the call's deadline.
	defaultCloseTimeout = time.Second
)

// Session is one T3 bearer session.
type Session struct {
	ID        string    `json:"session_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Sessions keeps one T3 session in a file and issues a new one when it is
// missing, refused or near its expiry. Concurrent t3-call processes may each
// issue one at the same moment; the extra session is never used again and
// T3 ends it at its expiry.
type Sessions struct {
	Path  string
	Issue func(ctx context.Context) (Session, error)
	Now   func() time.Time
}

// Token returns a usable bearer token. renew replaces the cached session even
// when it has not expired (T3 refused it).
func (s *Sessions) Token(ctx context.Context, renew bool) (string, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if !renew {
		if cached, ok := s.read(); ok && cached.ExpiresAt.Sub(now()) > SessionMargin {
			return cached.Token, nil
		}
	}
	issued, err := s.Issue(ctx)
	if err != nil {
		return "", err
	}
	// A cache that cannot be written only costs the next call a new session.
	_ = s.write(issued)
	return issued.Token, nil
}

func (s *Sessions) read() (Session, bool) {
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		return Session{}, false
	}
	var cached Session
	if json.Unmarshal(raw, &cached) != nil || cached.Token == "" {
		return Session{}, false
	}
	return cached, true
}

// write replaces the file atomically. os.CreateTemp makes it mode 0600.
func (s *Sessions) write(session Session) error {
	raw, err := json.Marshal(session)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("T3 session: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".t3-session-*")
	if err != nil {
		return fmt.Errorf("T3 session: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("T3 session: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("T3 session: %w", err)
	}
	if err := os.Rename(name, s.Path); err != nil {
		return fmt.Errorf("T3 session: %w", err)
	}
	return nil
}

// CLIIssuer issues a session with the t3 CLI: `t3 auth session issue` with the
// device's scopes, subject, label and TTL. The token is read from stdout and
// never printed.
func CLIIssuer(bin, home string) func(ctx context.Context) (Session, error) {
	return func(ctx context.Context) (Session, error) {
		args := []string{"auth", "session", "issue"}
		for _, scope := range SessionScopes {
			args = append(args, "--scope", scope)
		}
		args = append(args, "--subject", sessionSubject, "--label", sessionLabel,
			"--ttl", fmt.Sprintf("%dm", int(SessionTTL/time.Minute)), "--json", "--base-dir", home)
		cmd := exec.CommandContext(ctx, bin, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return Session{}, fmt.Errorf("t3 auth session issue: %v: %s", err, tail(stderr.String(), 300))
		}
		return parseIssued(stdout.Bytes())
	}
}

// parseIssued reads the JSON object `t3 auth session issue --json` prints.
func parseIssued(stdout []byte) (Session, error) {
	start, end := bytes.IndexByte(stdout, '{'), bytes.LastIndexByte(stdout, '}')
	if start < 0 || end < start {
		return Session{}, errors.New("t3 auth session issue printed no session")
	}
	var issued struct {
		SessionID string    `json:"sessionId"`
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(stdout[start:end+1], &issued); err != nil || issued.SessionID == "" || issued.Token == "" || issued.ExpiresAt.IsZero() {
		return Session{}, errors.New("t3 auth session issue printed no session")
	}
	return Session{ID: issued.SessionID, Token: issued.Token, ExpiresAt: issued.ExpiresAt}, nil
}
