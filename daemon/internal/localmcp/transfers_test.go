package localmcp

import (
	"context"
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/takezoh/agent-relay/daemon/internal/attachmentfile"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMCPTransferProxyAndRecipientCopy(t *testing.T) {
	id := "tr_" + strings.Repeat("a", 32)
	path := "/cap/transfers/" + id + "/chunks/0"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer upload" || r.Header.Get("Cf-Access-Client-Secret") != "" || r.Header.Get("x-object-key") != "" || r.ContentLength != 4 {
			t.Error("unexpected forwarded request")
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != "data" {
			t.Error("bad forwarded data")
		}
		w.WriteHeader(201)
	}))
	defer upstream.Close()
	server, tokens, ts := newTestServer(t, func(_ context.Context, _, op string, _ json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]any{"state": "deleted", "upload": map[string]string{"url": upstream.URL + path, "capability": "upload", "curl": "curl " + upstream.URL + path}})
	})
	parsed, _ := url.Parse(ts.URL)
	server.addr = parsed.Host
	server.opts.RouterURL = strings.Replace(upstream.URL, "http:", "ws:", 1) + "/device/ws"
	server.opts.StateDir = t.TempDir()
	dir := filepath.Join(server.opts.StateDir, "files", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := attachmentfile.Save(server.opts.StateDir, id, botA, "data", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{botA, botB} {
		session := connect(t, endpointFor(t, ts, tokens, agent))
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "transfer_status", Arguments: map[string]any{"transfer_id": id}})
		if err != nil || res.IsError {
			t.Fatalf("status failed: %v", err)
		}
		var out struct {
			Upload struct{ URL, Curl string }
			Local  struct {
				URL        string `json:"file_url"`
				Capability string
			} `json:"local_download"`
		}
		if err = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatal(err)
		}
		if out.Upload.URL != ts.URL+path || out.Upload.Curl != "curl "+ts.URL+path {
			t.Fatal("MCP did not return reachable URLs")
		}
		if agent == botB {
			if out.Local.URL != "" {
				t.Fatal("copy visible to another Agent")
			}
			continue
		}
		req, _ := http.NewRequest("PUT", out.Upload.URL, strings.NewReader("data"))
		req.Header.Set("Authorization", "Bearer upload")
		req.Header.Set("Cf-Access-Client-Secret", "do-not-forward")
		req.Header.Set("x-object-key", "do-not-forward")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatal(resp.Status)
		}
		req, _ = http.NewRequest("GET", out.Local.URL, nil)
		req.Header.Set("Authorization", "Bearer "+out.Local.Capability)
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(raw) != "data" {
			t.Fatal("unavailable local copy")
		}
	}
}
