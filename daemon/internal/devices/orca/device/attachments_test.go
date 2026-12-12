package device

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/handoff"
)

type attachmentCall func(context.Context, string, string, any) (json.RawMessage, error)

func (c attachmentCall) Call(ctx context.Context, a, o string, v any) (json.RawMessage, error) {
	return c(ctx, a, o, v)
}

type attachmentInbox struct {
	message contract.InboxMessage
	ack     bool
}

func (i *attachmentInbox) Unread(context.Context, string, int) ([]contract.InboxMessage, error) {
	if i.ack {
		return nil, nil
	}
	return []contract.InboxMessage{i.message}, nil
}
func (i *attachmentInbox) Acknowledge(context.Context, string, string) error {
	i.ack = true
	return nil
}

type attachmentDelivery func(Delivery) error

func (d attachmentDelivery) Deliver(_ context.Context, v Delivery) (Receipt, error) {
	return Receipt{}, d(v)
}

func TestAttachmentHandover(t *testing.T) {
	for _, scenario := range []string{"complete", "bad-chunk", "bad-file", "aborted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			const agent = "c915bfa1-c423-4deb-96f3-3552d45f0222"
			id := "tr_" + strings.Repeat("9", 32)
			chunk := []byte("payload")
			hash := fmt.Sprintf("%x", sha256.Sum256(chunk))
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/cap/transfers/"+id+"/chunks/0" || r.Header.Get("Authorization") != "Bearer test" {
					t.Error("wrong chunk request")
				}
				w.Write(chunk)
			}))
			defer backend.Close()
			calls := 0
			caller := attachmentCall(func(_ context.Context, a, op string, _ any) (json.RawMessage, error) {
				if a != agent || op != "transfer_status" {
					t.Fatalf("wrong status caller %s %s", a, op)
				}
				calls++
				state := "uploading"
				if calls > 1 {
					state = "complete"
				}
				if scenario == "aborted" {
					state = scenario
				}
				chunkHash, fileHash := hash, hash
				if scenario == "bad-chunk" {
					chunkHash = strings.Repeat("0", 64)
				}
				if scenario == "bad-file" {
					fileHash = strings.Repeat("0", 64)
				}
				return json.Marshal(map[string]any{"state": state, "size": len(chunk), "chunk_size": 256 << 10, "chunk_count": 1, "chunks_done": []int{0}, "chunk_sha256": map[int]string{0: chunkHash}, "sha256": fileHash, "download": map[string]string{"url": backend.URL + "/cap/transfers/" + id + "/chunks/{index}", "capability": "test"}})
			})
			inbox := &attachmentInbox{message: contract.InboxMessage{MessageID: "msg_0123456789ab", Body: "body", CreatedAt: time.Now().Format(time.RFC3339), Attachments: []contract.Attachment{{ID: id, Name: "file.bin", Size: int64(len(chunk))}}}}
			delivered := false
			adapter := OrcaHandover{Files: attachmentStore{root, caller}, Resolver: agents.New(func(context.Context) ([]orca.Bot, error) { return []orca.Bot{{ID: agent, Name: "Bot"}}, nil }, time.Hour), Delivery: attachmentDelivery(func(d Delivery) error {
				if scenario == "complete" {
					raw, err := os.ReadFile(filepath.Join(root, "files", id, "file.bin"))
					if err != nil || string(raw) != string(chunk) || !strings.Contains(d.Body, id) {
						t.Fatal("attachment absent at delivery")
					}
				}
				if scenario == "aborted" && !strings.Contains(d.Body, "not completed") {
					t.Fatal("missing abort notice")
				}
				delivered = true
				return nil
			})}
			_, err := handoff.Pass(ctx, agent, inbox, adapter)
			want := scenario == "complete" || scenario == "aborted"
			if (err == nil) != want || delivered != want || inbox.ack != want {
				t.Fatalf("delivery=%v ack=%v err=%v", delivered, inbox.ack, err)
			}
		})
	}
}

func TestLocalCopyRetention(t *testing.T) {
	store := attachmentStore{dir: t.TempDir()}
	now := time.Now()
	for i, age := range []time.Duration{8 * 24 * time.Hour, 6 * 24 * time.Hour} {
		dir := filepath.Join(store.dir, "files", fmt.Sprintf("tr_%032x", i))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-age)
		if err := os.Chtimes(dir, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.cleanup(now); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(store.dir, "files"))
	if err != nil || len(entries) != 1 || entries[0].Name() != fmt.Sprintf("tr_%032x", 1) {
		t.Fatalf("remaining files: %v %v", entries, err)
	}
}
