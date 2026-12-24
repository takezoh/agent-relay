// Package approval is the daemon's Agent Auth client: the machine half of the
// human-approval service (create a frozen request, read its state, complete
// it). Agent Auth is a separate service; this package only carries its three
// calls over HTTPS with the daemon's Access Service Token.
package approval

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Status is an Agent Auth request's state.
type Status string

// The states Agent Auth reports.
const (
	Pending   Status = "pending"
	Approved  Status = "approved"
	Denied    Status = "denied"
	Expired   Status = "expired"
	Completed Status = "completed"
)

// Operation is what Agent Auth freezes on create. ExpiresAt is Unix ms.
type Operation struct {
	Tool      string `json:"tool"`
	Input     string `json:"input"`
	Approver  string `json:"approver"`
	ExpiresAt int64  `json:"expiresAt"`
}

// State is one read of a request. Operation is set only while it is approved
// and not yet past its expiry.
type State struct {
	Status    Status     `json:"status"`
	Operation *Operation `json:"operation,omitempty"`
	Result    string     `json:"result,omitempty"`
}

// Client calls Agent Auth. Headers carry the Access Service Token.
type Client struct {
	// Origin is Agent Auth's exact origin (https://host[:port]).
	Origin  string
	Headers http.Header
	HTTP    *http.Client
	// Timeout bounds one call (default 15 s).
	Timeout time.Duration
}

// Create stores the frozen operation under id and returns the approval URL the
// designated human opens. The same id with the same operation is accepted
// again, so a retry is safe.
func (c *Client) Create(ctx context.Context, id string, op Operation) (string, error) {
	body, err := json.Marshal(op)
	if err != nil {
		return "", err
	}
	res, raw, err := c.do(ctx, http.MethodPut, "/device/approvals/"+url.PathEscape(id), "application/json", body)
	if err != nil {
		return "", err
	}
	if res.StatusCode/100 != 2 {
		return "", fmt.Errorf("agent auth refused the request (HTTP %d)", res.StatusCode)
	}
	var created struct {
		ApprovalURL string `json:"approvalUrl"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ApprovalURL == "" {
		return "", errors.New("agent auth returned no approval URL")
	}
	return created.ApprovalURL, nil
}

// Result reads a request this client created. A request Agent Auth no longer
// has (404 or 410) reads as expired.
func (c *Client) Result(ctx context.Context, id string) (State, error) {
	res, raw, err := c.do(ctx, http.MethodGet, "/device/approvals/"+url.PathEscape(id)+"/result", "", nil)
	if err != nil {
		return State{}, err
	}
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone {
		return State{Status: Expired}, nil
	}
	if res.StatusCode/100 != 2 {
		return State{}, fmt.Errorf("agent auth returned HTTP %d", res.StatusCode)
	}
	var state State
	if err := json.Unmarshal(raw, &state); err != nil {
		return State{}, fmt.Errorf("agent auth returned an unreadable state: %w", err)
	}
	switch state.Status {
	case Pending, Approved, Denied, Expired, Completed:
		return state, nil
	}
	return State{}, fmt.Errorf("agent auth returned an unknown status %q", state.Status)
}

// Complete stores the outcome of an approved operation. An identical retry is
// accepted.
func (c *Client) Complete(ctx context.Context, id, result string) error {
	res, _, err := c.do(ctx, http.MethodPut, "/device/approvals/"+url.PathEscape(id)+"/result", "text/plain", []byte(result))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("agent auth refused the result (HTTP %d)", res.StatusCode)
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, []byte, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Origin, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for name, values := range c.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{}
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := noRedirect.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("agent auth: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("agent auth: %w", err)
	}
	return res, raw, nil
}

// NewRequestID is an Agent Auth request id: the creation time in Unix ms (13
// digits), '-', then 16 random bytes in lower-case hex. The id carries its
// creation time, which bounds the request's life on the service.
func NewRequestID(now time.Time) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("approval: no randomness: " + err.Error())
	}
	return fmt.Sprintf("%013d-%s", now.UnixMilli(), hex.EncodeToString(b[:]))
}
