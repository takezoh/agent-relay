package wss

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// testServer is a WebSocket endpoint that counts connections and pings.
type testServer struct {
	*httptest.Server
	conns atomic.Int32
	pings atomic.Int32
}

func newTestServer(t *testing.T, onConn func(ctx context.Context, conn *websocket.Conn, n int)) *testServer {
	t.Helper()
	ts := &testServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/device", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			OnPingReceived: func(context.Context, []byte) bool {
				ts.pings.Add(1)
				return true
			},
		})
		if err != nil {
			return
		}
		n := int(ts.conns.Add(1))
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			defer cancel()
			defer conn.Close(websocket.StatusNormalClosure, "done")
			onConn(ctx, conn, n)
		}()
	})
	ts.Server = httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func (ts *testServer) wsURL() string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/device"
}

// dispatchFrameInbound builds the frame the Worker sends, including the
// frame-level protocol and expires_at that C-8 made mandatory.
func dispatchFrameInbound(messageID string, attempt int) wire.Inbound {
	return wire.Inbound{
		Type:      wire.TypeDispatch,
		Protocol:  wire.Version,
		ExpiresAt: time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		Attempt:   attempt,
		Message: &wire.Message{
			MessageID: messageID,
			BotID:     "c915bfa1-c423-4deb-96f3-3552d45f0222",
			Body:      "hello",
		},
	}
}

func testHello() wire.Hello {
	return wire.NewHello(wire.Device{ClientID: "id", Name: "test-device", Platform: "linux", DaemonVersion: "test"}, []wire.Bot{{BotID: "b-1", Name: "Developer"}}, "2026-12-06T11:59:58Z")
}

func readFrame(t *testing.T, conn *websocket.Conn) (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, raw, err := conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageText {
		t.Fatalf("unexpected message type %d", typ)
	}
	var frame map[string]any
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("frame is not JSON: %v (%s)", err, raw)
	}
	return frame, nil
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestHelloAndAckRoundTrip(t *testing.T) {
	acked := make(chan wire.Ack, 1)
	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		hello, err := readFrame(t, conn)
		if err != nil {
			t.Errorf("read hello: %v", err)
			return
		}
		if hello["type"] != "hello" {
			t.Errorf("first frame type = %v", hello["type"])
			return
		}
		if got := int(hello["protocol"].(float64)); got != wire.Version {
			t.Errorf("protocol = %d", got)
		}
		device := hello["device"].(map[string]any)
		if device["name"] != "test-device" {
			t.Errorf("device = %v", device)
		}
		bots := hello["bots"].([]any)
		if len(bots) != 1 {
			t.Errorf("bots = %v", bots)
		}

		frame := dispatchFrameInbound("msg_1", 1)
		raw, _ := json.Marshal(frame)
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Errorf("write dispatch: %v", err)
			return
		}
		reply, err := readFrame(t, conn)
		if err != nil {
			t.Errorf("read ack: %v", err)
			return
		}
		var ack wire.Ack
		raw, _ = json.Marshal(reply)
		if err := json.Unmarshal(raw, &ack); err != nil {
			t.Errorf("ack decode: %v", err)
			return
		}
		acked <- ack
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour, // not under test here
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  20 * time.Millisecond,
		OnFrame: func(_ context.Context, frame wire.Inbound) (any, error) {
			if frame.Type != wire.TypeDispatch || frame.Message == nil {
				t.Errorf("unexpected frame %+v", frame)
			}
			return wire.NewAck(frame.Message.MessageID, "msg_orca_1"), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runErr := make(chan error, 1)
	go func() { runErr <- client.Run(ctx) }()

	select {
	case ack := <-acked:
		if ack.MessageID != "msg_1" || ack.OrcaMessageID != "msg_orca_1" || ack.RequestID != "msg_orca_1" {
			t.Fatalf("ack = %+v", ack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no ack received")
	}
	cancel()
	if err := <-runErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want context.Canceled", err)
	}
}

func TestReconnectAfterServerCloses(t *testing.T) {
	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, n int) {
		if _, err := readFrame(t, conn); err != nil {
			return
		}
		if n == 1 {
			_ = conn.Close(websocket.StatusGoingAway, "try again")
			return
		}
		// Keep the second connection open until it is closed.
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	waitFor(t, 5*time.Second, func() bool { return server.conns.Load() >= 2 }, "a second connection")
	cancel()
	<-done
}

func TestHeartbeatPings(t *testing.T) {
	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		// Read keeps the connection's control-frame handling alive so pings are
		// answered and counted.
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: 20 * time.Millisecond,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	waitFor(t, 5*time.Second, func() bool { return server.pings.Load() >= 2 }, "heartbeat pings")
	if server.conns.Load() != 1 {
		t.Fatalf("a healthy heartbeat must not reconnect; connections = %d", server.conns.Load())
	}
	cancel()
	<-done
}

// A rejected credential (401/403) is a reason to wait, not to exit: the daemon
// is a resident process, and exiting takes the device offline until someone
// notices. The reason code is logged; the token never is.
func TestRejectedCredentialKeepsRetrying(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				http.Error(w, "denied", status)
			}))
			defer server.Close()

			var logs []string
			var mu sync.Mutex
			client, err := New(Options{
				URL:       "ws" + strings.TrimPrefix(server.URL, "http") + "/ws/device",
				Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
				Heartbeat: time.Hour,
				BaseDelay: 5 * time.Millisecond,
				MaxDelay:  10 * time.Millisecond,
				Log: func(format string, args ...any) {
					mu.Lock()
					logs = append(logs, fmt.Sprintf(format, args...))
					mu.Unlock()
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- client.Run(ctx) }()

			waitFor(t, 5*time.Second, func() bool { return hits.Load() >= 3 }, "repeated attempts")
			cancel()
			err = <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Run = %v, want context.Canceled (only the caller stops it)", err)
			}
			if hits.Load() < 3 {
				t.Fatalf("a rejected credential must be retried, got %d attempts", hits.Load())
			}

			mu.Lock()
			defer mu.Unlock()
			joined := strings.Join(logs, "\n")
			if !strings.Contains(joined, "credential_rejected_"+fmt.Sprint(status)) {
				t.Fatalf("the log must name the reason code:\n%s", joined)
			}
		})
	}
}

// Unreachable Workers are retried too: the daemon survives a network or proxy
// outage and connects once it is back.
func TestDialFailuresAreRetried(t *testing.T) {
	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	})
	var dials atomic.Int32
	real := DefaultDialer
	client, err := New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  10 * time.Millisecond,
		Dial: func(ctx context.Context, url string, headers http.Header) (Conn, error) {
			if dials.Add(1) <= 2 {
				return nil, errors.New("connection refused")
			}
			return real(ctx, url, headers)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	waitFor(t, 5*time.Second, func() bool { return server.conns.Load() >= 1 }, "a connection after the failures")
	if dials.Load() < 3 {
		t.Fatalf("expected the two failures plus a success, got %d dials", dials.Load())
	}
	cancel()
	<-done
}

func TestReasonCodeIsShortAndCredentialFree(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, "none"},
		{fmt.Errorf("%w: %w", ErrUnauthorized, &StatusError{Code: 401}), "credential_rejected_401"},
		{fmt.Errorf("%w: %w", ErrUnauthorized, &StatusError{Code: 403}), "credential_rejected_403"},
		{&StatusError{Code: 502}, "handshake_http_502"},
		{&stageError{stage: "hello", err: errors.New("reader failed")}, "hello_failed"},
		{&stageError{stage: "read", err: errors.New("gone")}, "read_failed"},
		{&stageError{stage: "heartbeat", err: errors.New("no pong")}, "heartbeat_failed"},
		{context.DeadlineExceeded, "timeout"},
		{errors.New("something else"), "connection_lost"},
	}
	for _, tc := range cases {
		if got := ReasonCode(tc.err); got != tc.want {
			t.Fatalf("ReasonCode(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	identity := func(d time.Duration) time.Duration { return d }
	if got := Backoff(1, time.Second, time.Minute, identity); got != time.Second {
		t.Fatalf("attempt 1 = %s", got)
	}
	if got := Backoff(3, time.Second, time.Minute, identity); got != 4*time.Second {
		t.Fatalf("attempt 3 = %s", got)
	}
	if got := Backoff(8, time.Second, time.Minute, identity); got != time.Minute {
		t.Fatalf("attempt 8 should be capped at a minute, got %s", got)
	}
	if got := Backoff(100, time.Second, 30*time.Second, identity); got != 30*time.Second {
		t.Fatalf("huge attempt = %s", got)
	}
	// Jitter stays inside +-20%.
	base := 8 * time.Second
	for i := 0; i < 100; i++ {
		got := Backoff(4, time.Second, time.Minute, defaultJitter)
		if got < base*8/10 || got > base*12/10 {
			t.Fatalf("jittered delay %s outside the expected band around %s", got, base)
		}
	}
}

func TestSendWithoutConnection(t *testing.T) {
	client, err := New(Options{
		URL:   "ws://127.0.0.1:1/ws/device",
		Hello: func(context.Context) (wire.Hello, error) { return testHello(), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Send(wire.NewAck("a", "b")); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("Send = %v, want ErrNotConnected", err)
	}
}

// TestDispatchDedupeOverSocket wires the real client to the real dispatch
// engine and sends the same dispatch frame twice: one Orca send, two acks.
func TestDispatchDedupeOverSocket(t *testing.T) {
	acks := make(chan wire.Ack, 4)
	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		if _, err := readFrame(t, conn); err != nil {
			return
		}
		frame := dispatchFrameInbound("msg_dup", 1)
		raw, _ := json.Marshal(frame)
		for i := 0; i < 2; i++ {
			if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
				return
			}
			reply, err := readFrame(t, conn)
			if err != nil {
				return
			}
			var ack wire.Ack
			body, _ := json.Marshal(reply)
			if err := json.Unmarshal(body, &ack); err != nil {
				return
			}
			acks <- ack
		}
	})

	var sends atomic.Int32
	engine := &dispatch.Engine{
		Resolve: func(context.Context, string, string) (orca.Bot, error) {
			return orca.Bot{ID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Name: "Developer"}, nil
		},
		Send: func(context.Context, dispatch.SendRequest) (dispatch.SendResult, error) {
			sends.Add(1)
			return dispatch.SendResult{Receipt: "msg_orca_9"}, nil
		},
		Store: dispatch.NewMemoryStore(10),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  20 * time.Millisecond,
		OnFrame: func(ctx context.Context, frame wire.Inbound) (any, error) {
			out := engine.HandleDispatch(ctx, frame)
			return out.Frame, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()

	var got []wire.Ack
	for i := 0; i < 2; i++ {
		select {
		case ack := <-acks:
			got = append(got, ack)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d acks received", len(got))
		}
	}
	if got[0].OrcaMessageID != "msg_orca_9" || got[1].OrcaMessageID != "msg_orca_9" {
		t.Fatalf("acks = %+v", got)
	}
	if sends.Load() != 1 {
		t.Fatalf("the duplicate frame must not reach Orca twice, sends = %d", sends.Load())
	}
}

// TestTwoStageAckOverSocket pins the order the Worker requires on one socket:
// the receipt ack (stage=daemon) is written before the Orca CLI runs, the
// orca-stage ack after it returns. run.go wires OnReceived the same way.
func TestTwoStageAckOverSocket(t *testing.T) {
	type staged struct {
		Stage         string `json:"stage"`
		MessageID     string `json:"message_id"`
		OrcaMessageID string `json:"orca_message_id"`
	}
	const messageID = "msg_0123456789ab"
	frames := make(chan staged, 4)
	var cliRan atomic.Bool

	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		if _, err := readFrame(t, conn); err != nil {
			return
		}
		frame := dispatchFrameInbound(messageID, 1)
		raw, _ := json.Marshal(frame)
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			return
		}
		for i := 0; i < 2; i++ {
			reply, err := readFrame(t, conn)
			if err != nil {
				return
			}
			var ack staged
			body, _ := json.Marshal(reply)
			if err := json.Unmarshal(body, &ack); err != nil {
				return
			}
			frames <- ack
		}
	})

	var client *Client
	engine := &dispatch.Engine{
		Resolve: func(context.Context, string, string) (orca.Bot, error) {
			return orca.Bot{ID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Name: "Developer"}, nil
		},
		Send: func(context.Context, dispatch.SendRequest) (dispatch.SendResult, error) {
			cliRan.Store(true)
			return dispatch.SendResult{Receipt: "msg_0219ae473770"}, nil
		},
		Store: dispatch.NewMemoryStore(10),
		OnReceived: func(rec *dispatch.Record) error {
			if cliRan.Load() {
				t.Errorf("the daemon ack must be written before the CLI runs")
			}
			return client.Send(wire.NewDaemonAck(rec.MessageID))
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	client, err = New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  20 * time.Millisecond,
		OnFrame: func(ctx context.Context, frame wire.Inbound) (any, error) {
			out := engine.HandleDispatch(ctx, frame)
			if out.Abort != nil {
				return nil, out.Abort
			}
			return out.Frame, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()

	var got []staged
	for i := 0; i < 2; i++ {
		select {
		case ack := <-frames:
			got = append(got, ack)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d frames received", len(got))
		}
	}
	if got[0].Stage != wire.StageDaemon || got[0].MessageID != messageID {
		t.Fatalf("first frame = %+v, want the daemon-stage ack", got[0])
	}
	if got[0].OrcaMessageID != "" {
		t.Fatalf("a daemon-stage ack must not carry an Orca id: %+v", got[0])
	}
	if got[1].Stage != wire.StageOrca || got[1].MessageID != messageID || got[1].OrcaMessageID != "msg_0219ae473770" {
		t.Fatalf("second frame = %+v, want the orca-stage ack", got[1])
	}
	if !cliRan.Load() {
		t.Fatal("the CLI was never run")
	}
}

func TestHeadersAreSentToTheServer(t *testing.T) {
	var mu sync.Mutex
	var seen http.Header
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	defer plain.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Options{
		URL:       "ws" + strings.TrimPrefix(plain.URL, "http") + "/ws/device",
		Headers:   http.Header{"CF-Access-Client-Id": []string{"the-id"}, "CF-Access-Client-Secret": []string{"the-secret"}},
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()

	waitFor(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen != nil
	}, "a handshake")
	mu.Lock()
	defer mu.Unlock()
	if seen.Get("CF-Access-Client-Id") != "the-id" || seen.Get("CF-Access-Client-Secret") != "the-secret" {
		t.Fatalf("headers = %v", seen)
	}
}

// TestRetryAfterNackSendsExactlyTwice covers the Worker's retry path: a
// refused attempt is nacked, and the same message id is sent once more when
// the Worker retries it.
func TestRetryAfterNackSendsExactlyTwice(t *testing.T) {
	results := make(chan map[string]any, 4)
	server := newTestServer(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		if _, err := readFrame(t, conn); err != nil {
			return
		}
		frame := dispatchFrameInbound("msg_retry", 1)
		raw, _ := json.Marshal(frame)
		for i := 0; i < 2; i++ {
			if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
				return
			}
			reply, err := readFrame(t, conn)
			if err != nil {
				return
			}
			results <- reply
		}
	})

	var attempts atomic.Int32
	engine := &dispatch.Engine{
		Resolve: func(context.Context, string, string) (orca.Bot, error) {
			return orca.Bot{ID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Name: "Developer"}, nil
		},
		Send: func(context.Context, dispatch.SendRequest) (dispatch.SendResult, error) {
			if attempts.Add(1) == 1 {
				return dispatch.SendResult{}, &orca.SendError{Outcome: orca.OutcomeRefused, Code: "already_in_chat", Message: "already in that chat", Retryable: true}
			}
			return dispatch.SendResult{Receipt: "msg_orca_retry"}, nil
		},
		Store: dispatch.NewMemoryStore(10),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := New(Options{
		URL:       server.wsURL(),
		Hello:     func(context.Context) (wire.Hello, error) { return testHello(), nil },
		Heartbeat: time.Hour,
		BaseDelay: 5 * time.Millisecond,
		MaxDelay:  20 * time.Millisecond,
		OnFrame: func(ctx context.Context, frame wire.Inbound) (any, error) {
			return engine.HandleDispatch(ctx, frame).Frame, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()

	first := <-results
	if first["type"] != "nack" || first["code"] != "already_in_chat" {
		t.Fatalf("first answer = %v", first)
	}
	second := <-results
	if second["type"] != "ack" || second["orca_message_id"] != "msg_orca_retry" {
		t.Fatalf("retry answer = %v", second)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}
