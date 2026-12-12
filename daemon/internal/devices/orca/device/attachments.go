package device

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/takezoh/agent-relay/daemon/internal/attachmentfile"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"golang.org/x/sync/errgroup"
)

type statusCaller interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}
type attachmentStore struct {
	dir    string
	caller statusCaller
}
type transferStatus struct {
	State     string
	Size      int64
	ChunkSize int64          `json:"chunk_size"`
	Count     int            `json:"chunk_count"`
	Done      []int          `json:"chunks_done"`
	Hashes    map[int]string `json:"chunk_sha256"`
	SHA256    string
	Download  struct{ URL, Capability string }
}

var downloadClient = &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (s attachmentStore) receive(ctx context.Context, agent, created string, a contract.Attachment) (string, error) {
	if s.dir == "" || s.caller == nil {
		return "", errors.New("attachment storage unavailable")
	}
	if !attachmentfile.ValidID.MatchString(a.ID) || a.Size < 0 || a.Size > 1<<30 {
		return "", errors.New("invalid attachment metadata")
	}
	stamp, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return "", err
	}
	name := attachmentfile.Name(a.Name)
	dir := filepath.Join(s.dir, "files", a.ID)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".part-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hashes := map[int]string{}
	for {
		wait := 0
		if len(hashes) > 0 {
			wait = 5
		}
		raw, err := s.caller.Call(ctx, agent, "transfer_status", map[string]any{"transfer_id": a.ID, "wait_seconds": wait})
		if err != nil {
			return "", err
		}
		var st transferStatus
		if err = json.Unmarshal(raw, &st); err != nil {
			return "", err
		}
		if st.State == "aborted" || st.State == "deleted" {
			return fmt.Sprintf("Attachment %q was not completed or is no longer available.", a.Name), nil
		}
		if st.Size != a.Size || st.ChunkSize < 256<<10 || st.ChunkSize > 64<<20 || st.Count != int((a.Size+st.ChunkSize-1)/st.ChunkSize) {
			return "", errors.New("invalid transfer dimensions")
		}

		for _, i := range st.Done {
			hash := st.Hashes[i]
			if i < 0 || i >= st.Count || len(hash) != 64 {
				return "", errors.New("invalid chunk metadata")
			}
		}
		group, gctx := errgroup.WithContext(ctx)
		group.SetLimit(4)
		for _, i := range st.Done {
			hash := st.Hashes[i]
			if hashes[i] == hash {
				continue
			}
			group.Go(func() error { return fetchChunk(gctx, f, a.ID, i, hash, st) })
		}
		if err = group.Wait(); err != nil {
			return "", err
		}
		for _, i := range st.Done {
			hashes[i] = st.Hashes[i]
		}
		if st.State == "complete" {
			if len(hashes) != st.Count {
				return "", errors.New("incomplete attachment")
			}
			if st.SHA256 != "" {
				if _, err = f.Seek(0, io.SeekStart); err != nil {
					return "", err
				}
				h := sha256.New()
				if _, err = io.Copy(h, f); err != nil {
					return "", err
				}
				if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), st.SHA256) {
					return "", errors.New("attachment checksum mismatch")
				}
			}
			if err = f.Close(); err != nil {
				return "", err
			}
			dest := filepath.Join(dir, name)
			if err = os.Rename(f.Name(), dest); err != nil {
				return "", err
			}
			if err = attachmentfile.Save(s.dir, a.ID, agent, name, stamp); err != nil {
				return "", err
			}
			if err = os.Chtimes(dir, stamp, stamp); err != nil {
				return "", err
			}
			return fmt.Sprintf("Attachment %q (%d bytes): %s. Call transfer_status with transfer_id %s for a local_download URL and bearer capability.", a.Name, a.Size, dest, a.ID), nil
		}
		if st.State != "uploading" {
			return "", errors.New("unexpected transfer state")
		}
		if len(hashes) == 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
}

func fetchChunk(ctx context.Context, f *os.File, id string, i int, hash string, st transferStatus) error {
	index := strconv.Itoa(i)
	u, err := url.Parse(strings.ReplaceAll(st.Download.URL, "{index}", index))
	if err != nil || u.Path != "/cap/transfers/"+id+"/chunks/"+index {
		return errors.New("invalid transfer URL")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+st.Download.Capability)
	resp, err := downloadClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("chunk download returned HTTP %d", resp.StatusCode)
	}
	length := min(st.ChunkSize, st.Size-int64(i)*st.ChunkSize)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(io.NewOffsetWriter(f, int64(i)*st.ChunkSize), h), io.LimitReader(resp.Body, length+1))
	if err != nil {
		return err
	}
	if n != length || hex.EncodeToString(h.Sum(nil)) != hash {
		return errors.New("chunk integrity mismatch")
	}
	return nil
}

func (s attachmentStore) cleanup(now time.Time) error {
	root := filepath.Join(s.dir, "files")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !attachmentfile.ValidID.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err == nil && !info.ModTime().Add(7*24*time.Hour).After(now) {
			err = os.RemoveAll(filepath.Join(root, entry.Name()))
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s attachmentStore) cleanupLoop(ctx context.Context, logf func(string, ...any)) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := s.cleanup(time.Now()); err != nil {
			logf("attachment cleanup: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
