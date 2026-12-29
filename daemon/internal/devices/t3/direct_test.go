package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/t3/fake"
)

// issuer hands out tok-1, tok-2, ... each valid for ttl from now.
type issuer struct {
	now    func() time.Time
	ttl    time.Duration
	issued int
}

func (i *issuer) issue(context.Context) (Session, error) {
	i.issued++
	return Session{ID: fmt.Sprintf("s-%d", i.issued), Token: fmt.Sprintf("tok-%d", i.issued), ExpiresAt: i.now().Add(i.ttl)}, nil
}

func newSessions(t *testing.T, now func() time.Time) (*Sessions, *issuer) {
	is := &issuer{now: now, ttl: SessionTTL}
	return &Sessions{Path: filepath.Join(t.TempDir(), SessionFileName), Issue: is.issue, Now: now}, is
}

func TestSessionsReuseTheCachedSessionUntilNearItsExpiry(t *testing.T) {
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return clock }
	sessions, is := newSessions(t, now)
	ctx := context.Background()

	first, _ := sessions.Token(ctx, false)
	clock = clock.Add(SessionTTL - SessionMargin - time.Second)
	again, _ := sessions.Token(ctx, false)
	if first != "tok-1" || again != "tok-1" || is.issued != 1 {
		t.Fatalf("tokens %q %q, issued %d", first, again, is.issued)
	}
	clock = clock.Add(2 * time.Second)
	renewed, _ := sessions.Token(ctx, false)
	if renewed != "tok-2" {
		t.Fatalf("a session inside the margin was reused: %q", renewed)
	}
	forced, _ := sessions.Token(ctx, true)
	if forced != "tok-3" {
		t.Fatalf("renew did not issue: %q", forced)
	}
	// The cache survives the process: a new Sessions reads the file.
	next := &Sessions{Path: sessions.Path, Issue: is.issue, Now: now}
	if tok, _ := next.Token(ctx, false); tok != "tok-3" || is.issued != 3 {
		t.Fatalf("cached session not read from the file: %q", tok)
	}
	info, err := os.Stat(sessions.Path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("session file mode %v", mode)
	}
}

func TestParseIssuedReadsTheCLIAnswer(t *testing.T) {
	got, err := parseIssued([]byte("note\n{\"sessionId\":\"s\",\"token\":\"t\",\"expiresAt\":\"2026-12-29T08:11:44.153Z\",\"scopes\":[\"orchestration:read\"]}\n"))
	if err != nil || got.ID != "s" || got.Token != "t" || got.ExpiresAt.IsZero() {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := parseIssued([]byte(`{"sessionId":"s"}`)); err == nil {
		t.Fatal("an answer without a token was accepted")
	}
}

func TestDirectListsAndCallsWithOneMCPSessionEach(t *testing.T) {
	for _, sse := range []bool{false, true} {
		server := fake.New("tok-1", []json.RawMessage{fake.Definition("t3_thread_list")})
		if sse {
			server.UseEventStream()
		}
		sessions, _ := newSessions(t, time.Now)
		direct := &Direct{Origin: server.URL, Sessions: sessions}
		tools, err := direct.ListTools(context.Background())
		if err != nil || len(tools) != 1 {
			t.Fatalf("sse=%v: tools %s, %v", sse, tools, err)
		}
		result, err := direct.CallTool(context.Background(), "t3_thread_list", json.RawMessage(`{"projectId":"p"}`))
		if err != nil || !strings.Contains(string(result), `"tool":"t3_thread_list"`) {
			t.Fatalf("sse=%v: result %s, %v", sse, result, err)
		}
		if calls := server.Calls(); len(calls) != 1 || calls[0].Arguments["projectId"] != "p" {
			t.Fatalf("sse=%v: calls %+v", sse, calls)
		}
		if opened, closed := server.Sessions(); opened != 2 || closed != 2 {
			t.Fatalf("sse=%v: sessions opened %d closed %d", sse, opened, closed)
		}
		server.Close()
	}
}

func TestDirectReplacesARefusedSessionOnce(t *testing.T) {
	server := fake.New("tok-2", nil)
	defer server.Close()
	sessions, is := newSessions(t, time.Now)
	direct := &Direct{Origin: server.URL, Sessions: sessions}
	if _, err := direct.CallTool(context.Background(), "t3_thread_list", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("call after a refused session: %v", err)
	}
	if is.issued != 2 || len(server.Calls()) != 1 {
		t.Fatalf("issued %d, calls %d", is.issued, len(server.Calls()))
	}
	server.Refuse("tok-2")
	_, err := direct.CallTool(context.Background(), "t3_thread_list", json.RawMessage(`{}`))
	if !errors.Is(err, errUnauthorized) || is.issued != 3 {
		t.Fatalf("second refusal: %v, issued %d", err, is.issued)
	}
}

func TestDirectReportsT3RPCErrors(t *testing.T) {
	server := fake.New("tok-1", nil)
	defer server.Close()
	sessions, _ := newSessions(t, time.Now)
	direct := &Direct{Origin: server.URL, Sessions: sessions}
	_, err := direct.CallTool(context.Background(), "t3_thread_launch", json.RawMessage(`{}`))
	var rpc *RPCError
	if !errors.As(err, &rpc) || rpc.Code != rpcInvalidParams {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveOriginAcceptsOnlyLoopback(t *testing.T) {
	home := t.TempDir()
	if got, err := ResolveOrigin(home); err != nil || got != DefaultOrigin {
		t.Fatalf("no record: %q %v", got, err)
	}
	write := func(origin string) {
		dir := filepath.Join(home, "userdata")
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, "server-runtime.json"), []byte(fmt.Sprintf(`{"origin":%q}`, origin)), 0o600)
	}
	write("http://127.0.0.1:4000/")
	if got, err := ResolveOrigin(home); err != nil || got != "http://127.0.0.1:4000" {
		t.Fatalf("loopback record: %q %v", got, err)
	}
	write("http://192.0.2.10:3773")
	if _, err := ResolveOrigin(home); err == nil {
		t.Fatal("a non-loopback origin was accepted")
	}
}
