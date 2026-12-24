package approval

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// A small Agent Auth stand-in over real HTTP: it checks the Service Token
// headers, keeps one record per id, and answers like the service does.
type stubService struct {
	mu      sync.Mutex
	records map[string]Operation
	results map[string]string
	status  map[string]Status
	seen    []string
}

func (s *stubService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, r.Method+" "+r.URL.Path)
	if r.Header.Get("CF-Access-Client-Id") != "client.access" || r.Header.Get("CF-Access-Client-Secret") != "secret" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/device/approvals/"), "/result")
	switch {
	case r.Method == http.MethodPut && !strings.HasSuffix(r.URL.Path, "/result"):
		var op Operation
		if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&op) != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if old, ok := s.records[id]; ok && old != op {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		s.records[id] = op
		_ = json.NewEncoder(w).Encode(map[string]string{"approvalUrl": "https://approval.example.invalid/approval/" + id})
	case r.Method == http.MethodGet:
		op, ok := s.records[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		state := State{Status: s.status[id]}
		if state.Status == "" {
			state.Status = Pending
		}
		if state.Status == Approved {
			state.Operation = &op
		}
		_ = json.NewEncoder(w).Encode(state)
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "text/plain" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if old, ok := s.results[id]; ok && old != string(body) {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		s.results[id] = string(body)
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func newStub(t *testing.T) (*stubService, *Client) {
	t.Helper()
	stub := &stubService{records: map[string]Operation{}, results: map[string]string{}, status: map[string]Status{}}
	server := httptest.NewServer(stub)
	t.Cleanup(server.Close)
	headers := http.Header{}
	headers.Set("CF-Access-Client-Id", "client.access")
	headers.Set("CF-Access-Client-Secret", "secret")
	return stub, &Client{Origin: server.URL, Headers: headers, HTTP: server.Client()}
}

func TestClientCreatesReadsAndCompletes(t *testing.T) {
	stub, client := newStub(t)
	ctx := context.Background()
	id := NewRequestID(time.UnixMilli(1798121199920))
	op := Operation{Tool: "orca.decide", Input: `{"caller":"x"}`, Approver: "owner-subject", ExpiresAt: 1798122099920}

	url, err := client.Create(ctx, id, op)
	if err != nil || url != "https://approval.example.invalid/approval/"+id {
		t.Fatalf("create = %q, %v", url, err)
	}
	if _, err := client.Create(ctx, id, op); err != nil {
		t.Fatalf("an identical retry must be accepted: %v", err)
	}
	altered := op
	altered.Input = "changed"
	if _, err := client.Create(ctx, id, altered); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("an altered retry must be refused: %v", err)
	}

	state, err := client.Result(ctx, id)
	if err != nil || state.Status != Pending || state.Operation != nil {
		t.Fatalf("pending = %+v, %v", state, err)
	}
	stub.mu.Lock()
	stub.status[id] = Approved
	stub.mu.Unlock()
	state, err = client.Result(ctx, id)
	if err != nil || state.Status != Approved || state.Operation == nil || *state.Operation != op {
		t.Fatalf("approved = %+v, %v", state, err)
	}
	if err := client.Complete(ctx, id, `{"results":[]}`); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := client.Complete(ctx, id, `{"results":[]}`); err != nil {
		t.Fatalf("an identical completion must be accepted: %v", err)
	}

	missing, err := client.Result(ctx, NewRequestID(time.Now()))
	if err != nil || missing.Status != Expired {
		t.Fatalf("a request Agent Auth no longer has reads expired: %+v, %v", missing, err)
	}
	if want := "PUT /device/approvals/" + id; stub.seen[0] != want {
		t.Fatalf("first call = %s, want %s", stub.seen[0], want)
	}
}

func TestClientReportsRefusalsAsErrors(t *testing.T) {
	_, client := newStub(t)
	client.Headers = http.Header{}
	if _, err := client.Create(context.Background(), NewRequestID(time.Now()), Operation{Tool: "t"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("create without the token = %v", err)
	}
	if _, err := client.Result(context.Background(), NewRequestID(time.Now())); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("result without the token = %v", err)
	}
}

func TestRequestIDCarriesItsCreationTime(t *testing.T) {
	id := NewRequestID(time.UnixMilli(1798121199920))
	if !regexp.MustCompile(`^1798121199920-[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("id = %s", id)
	}
	if NewRequestID(time.UnixMilli(1)) == NewRequestID(time.UnixMilli(1)) {
		t.Fatal("two ids must differ")
	}
}
