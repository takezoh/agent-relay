package localmcp

import (
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/attachmentfile"
)

var transferPath = regexp.MustCompile("^/cap/transfers/tr_[a-f0-9]{32}(/chunks/[0-9]+)?$")

func (s *Server) transferProxy(w http.ResponseWriter, r *http.Request) {
	if !transferPath.MatchString(r.URL.EscapedPath()) || (r.Method != "GET" && r.Method != "PUT") {
		http.NotFound(w, r)
		return
	}
	target, err := url.Parse(s.opts.RouterURL)
	if err != nil || target.Host == "" {
		http.Error(w, "relay unavailable", 503)
		return
	}
	switch target.Scheme {
	case "wss":
		target.Scheme = "https"
	case "ws":
		target.Scheme = "http"
	default:
		http.Error(w, "relay unavailable", 503)
		return
	}
	proxy := httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.Out.URL = &url.URL{Scheme: target.Scheme, Host: target.Host, Path: r.URL.Path}
		p.Out.Host = target.Host
		p.Out.Header = make(http.Header)
		p.Out.Header.Set("Accept-Encoding", "identity")
		for _, name := range []string{"Authorization", "Range", "X-Relay-Sha256", "Content-Length", "Accept"} {
			if v := r.Header.Get(name); v != "" {
				p.Out.Header.Set(name, v)
			}
		}
	}}
	proxy.ServeHTTP(w, r)
}

// transferOrigin is where this bot reaches the transfer proxy: the host its
// endpoint was registered with, not the request's Host. The sbx proxy hands a
// VM bot's request on as Host: localhost:<port>, and a Host the caller chose
// must not decide where a capability is sent. A bot registered by hand
// (URLFor never ran for it) gets loopback.
func (s *Server) transferOrigin(agentID string) string {
	s.mu.RLock()
	host, ok := s.hosts[agentID]
	s.mu.RUnlock()
	if !ok {
		host = LoopbackHost
	}
	_, port, _ := net.SplitHostPort(s.Addr())
	return "http://" + net.JoinHostPort(host, port)
}

func localURLs(raw json.RawMessage, origin string) json.RawMessage {
	var result map[string]json.RawMessage
	if origin == "" || json.Unmarshal(raw, &result) != nil {
		return raw
	}
	for _, key := range []string{"upload", "download"} {
		if value, ok := result[key]; ok {
			if rewritten, ok := rewriteDescriptor(value, origin); ok {
				result[key] = rewritten
			}
		}
	}
	// list_attachments carries one download descriptor per attachment.
	if attachments, ok := result["attachments"]; ok {
		var rows []map[string]json.RawMessage
		if json.Unmarshal(attachments, &rows) == nil {
			changed := false
			for _, row := range rows {
				if value, ok := row["download"]; ok {
					if rewritten, ok := rewriteDescriptor(value, origin); ok {
						row["download"] = rewritten
						changed = true
					}
				}
			}
			if changed {
				if encoded, err := json.Marshal(rows); err == nil {
					result["attachments"] = encoded
				}
			}
		}
	}
	out, _ := json.Marshal(result)
	return out
}

// rewriteDescriptor points one descriptor's URLs at the daemon's transfer proxy,
// so a sandbox bot reaches them through the host instead of the public origin.
func rewriteDescriptor(raw json.RawMessage, origin string) (json.RawMessage, bool) {
	var desc map[string]any
	if json.Unmarshal(raw, &desc) != nil {
		return nil, false
	}
	shown, _ := desc["url"].(string)
	parsed, err := url.Parse(shown)
	if err != nil || parsed.Host == "" {
		return nil, false
	}
	old := parsed.Scheme + "://" + parsed.Host + "/cap/transfers/"
	for _, field := range []string{"url", "file_url", "curl"} {
		if value, ok := desc[field].(string); ok {
			desc[field] = strings.ReplaceAll(value, old, origin+"/cap/transfers/")
		}
	}
	out, err := json.Marshal(desc)
	if err != nil {
		return nil, false
	}
	return out, true
}

func (s *Server) withLocalDownload(raw, args json.RawMessage, agent, origin string) json.RawMessage {
	var req struct {
		ID string `json:"transfer_id"`
	}
	if origin == "" || json.Unmarshal(args, &req) != nil {
		return raw
	}
	record, ok := attachmentfile.Load(s.opts.StateDir, req.ID)
	if !ok || record.Agent != agent {
		return raw
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || result == nil {
		return raw
	}
	result["local_download"] = map[string]any{"file_url": origin + "/files/" + req.ID, "capability": record.Token, "capability_expires_at": record.Expires}
	data, _ := json.Marshal(result)
	return data
}
func (s *Server) localFile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/files/")
	record, ok := attachmentfile.Load(s.opts.StateDir, id)
	if !ok || r.Method != "GET" || subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(record.Token)) != 1 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, filepath.Join(s.opts.StateDir, "files", id, record.Name))
}
