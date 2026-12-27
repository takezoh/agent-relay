package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(key string) string { return m[key] }
}

func TestSecretNeverPrints(t *testing.T) {
	token := Token{ClientID: NewSecret("client-id-value"), ClientSecret: NewSecret("super-secret-value")}
	rendered := fmt.Sprintf("%v %+v %#v %s", token.ClientSecret, token.ClientSecret, token.ClientSecret, token.ClientSecret.Value())
	if strings.Contains(rendered, "super-secret-value") && !strings.HasSuffix(rendered, "super-secret-value") {
		t.Fatalf("secret leaked through fmt: %s", rendered)
	}
	// Value() is the only way to read it.
	if token.ClientSecret.Value() != "super-secret-value" {
		t.Fatal("Value() must return the secret")
	}
	if token.ClientSecret.String() != "[redacted]" {
		t.Fatalf("String() = %q", token.ClientSecret.String())
	}
	raw, err := json.Marshal(token)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "super-secret-value") || strings.Contains(string(raw), "client-id-value") {
		t.Fatalf("secret leaked through JSON: %s", raw)
	}
	if strings.Contains(fmt.Sprintf("%v", token.ClientSecret), "super") {
		t.Fatalf("secret leaked through %%v: %s", token.ClientSecret)
	}
}

func TestLoadDefaultsAndEnv(t *testing.T) {
	cfg, err := Load(Flags{}, env(map[string]string{
		EnvURL:          "wss://relay.example.com/device/ws",
		EnvClientID:     "id",
		EnvClientSecret: "secret",
		EnvStateDir:     "/tmp/relay-state",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MCPAddr != DefaultMCPAddr {
		t.Fatalf("MCPAddr = %q", cfg.MCPAddr)
	}
	if cfg.Heartbeat != DefaultHeartbeat || cfg.SendTimeout != DefaultSendTimeout {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.OrcaTimeout != DefaultOrcaTimeout {
		t.Fatalf("OrcaTimeout = %s, want %s", cfg.OrcaTimeout, DefaultOrcaTimeout)
	}
	if cfg.TokenSource != "environment" {
		t.Fatalf("TokenSource = %q", cfg.TokenSource)
	}
	if cfg.AgentTokensPath != filepath.Join("/tmp/relay-state", DefaultAgentTokensName) {
		t.Fatalf("AgentTokensPath = %q", cfg.AgentTokensPath)
	}
	if cfg.ToolName != DefaultToolName {
		t.Fatalf("ToolName = %q", cfg.ToolName)
	}
}

func TestFlagsWinOverEnvironment(t *testing.T) {
	cfg, err := Load(Flags{
		URL:        "ws://127.0.0.1:8787",
		DeviceName: "flag-device",
		MCPAddr:    "127.0.0.1:9999",
		Heartbeat:  5 * time.Second,
	}, env(map[string]string{
		EnvURL:        "wss://env.example/device/ws",
		EnvDeviceName: "env-device",
		EnvMCPAddr:    "127.0.0.1:1111",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DeviceName != "flag-device" || cfg.MCPAddr != "127.0.0.1:9999" || cfg.Heartbeat != 5*time.Second {
		t.Fatalf("flags did not win: %+v", cfg)
	}
	if cfg.WorkerURL != "ws://127.0.0.1:8787/device/ws" {
		t.Fatalf("default path not added: %q", cfg.WorkerURL)
	}
}

func TestLoadRejectsBadSettings(t *testing.T) {
	cases := []struct {
		name string
		vals map[string]string
		want string
	}{
		{"missing url", map[string]string{}, EnvURL},
		{"http url", map[string]string{EnvURL: "https://example.com/ws"}, "wss"},
		{"half token", map[string]string{EnvURL: "wss://x/y", EnvClientID: "id"}, "together"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(Flags{}, env(tc.vals))
			if err == nil {
				t.Fatalf("expected an error mentioning %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadRejectsNonLoopbackMCPAddr(t *testing.T) {
	_, err := Load(Flags{MCPAddr: "0.0.0.0:8765"}, env(map[string]string{EnvURL: "wss://x/y"}))
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected a loopback error, got %v", err)
	}
}

func TestLoadTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	if err := os.WriteFile(path, []byte(`{"client_id":"file-id","client_secret":"file-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Flags{TokenFile: path, URL: "wss://x/y"}, env(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Token.Present() || cfg.Token.ClientSecret.Value() != "file-secret" {
		t.Fatalf("token not loaded: %+v", cfg)
	}
	if !strings.HasPrefix(cfg.TokenSource, "file:") {
		t.Fatalf("TokenSource = %q", cfg.TokenSource)
	}
}

func TestLoadTokenFileTooOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	if err := os.WriteFile(path, []byte(`{"client_id":"a","client_secret":"b"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(Flags{TokenFile: path, URL: "wss://x/y"}, env(nil))
	if err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("expected a permissions error, got %v", err)
	}
}

func TestLoadTokenFileAndEnvConflict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	if err := os.WriteFile(path, []byte(`{"client_id":"a","client_secret":"b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(Flags{TokenFile: path, URL: "wss://x/y"}, env(map[string]string{
		EnvClientID: "id", EnvClientSecret: "secret",
	}))
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected an ambiguity error, got %v", err)
	}
}

func TestNormalizeWorkerURL(t *testing.T) {
	if got := NormalizeWorkerURL("wss://relay.example.com"); got != "wss://relay.example.com/device/ws" {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeWorkerURL("wss://relay.example.com/custom"); got != "wss://relay.example.com/custom" {
		t.Fatalf("path must be preserved: %q", got)
	}
}

func TestIsUUID(t *testing.T) {
	if !IsUUID("c915bfa1-c423-4deb-96f3-3552d45f0222") {
		t.Fatal("valid UUID rejected")
	}
	for _, bad := range []string{"", "Developer", "c915bfa1-c423-4deb-96f3-3552d45f022", "c915bfa1-c423-4deb-96f3-3552d45f022z"} {
		if IsUUID(bad) {
			t.Fatalf("%q accepted as a UUID", bad)
		}
	}
}

func TestSendTypeFollowsFlagThenEnvironment(t *testing.T) {
	cfg, err := Load(Flags{}, env(map[string]string{EnvURL: "wss://x/y"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SendType != "question" {
		t.Fatalf("SendType = %q, want the default %q", cfg.SendType, DefaultSendType)
	}

	fromEnv, err := Load(Flags{}, env(map[string]string{EnvURL: "wss://x/y", EnvSendType: "handoff"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if fromEnv.SendType != "handoff" {
		t.Fatalf("SendType = %q, want handoff from the environment", fromEnv.SendType)
	}

	fromFlag, err := Load(Flags{SendType: "handoff"}, env(map[string]string{EnvURL: "wss://x/y", EnvSendType: "question"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if fromFlag.SendType != "handoff" {
		t.Fatalf("SendType = %q, the flag must win", fromFlag.SendType)
	}
}

// A CLI call must always be bounded: the desktop app (Orca.exe) pointed at by
// ORCA_BIN opens a GUI and never returns, so the default is part of the
// contract and --orca-timeout can make it shorter or longer.
func TestOrcaTimeoutDefaultsAndFlag(t *testing.T) {
	base := map[string]string{
		EnvURL:          "wss://relay.example.com/device/ws",
		EnvClientID:     "id",
		EnvClientSecret: "secret",
	}
	cfg, err := Load(Flags{}, env(base))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OrcaTimeout != 20*time.Second {
		t.Fatalf("OrcaTimeout = %s, want 20s", cfg.OrcaTimeout)
	}

	cfg, err = Load(Flags{OrcaTimeout: 5 * time.Second}, env(base))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OrcaTimeout != 5*time.Second {
		t.Fatalf("the flag must win: %s", cfg.OrcaTimeout)
	}

	cfg.OrcaTimeout = 0
	if err := (Config{WorkerURL: "wss://relay.example.com/device/ws", OrcaTimeout: 0}).Validate(); err == nil ||
		!strings.Contains(err.Error(), "orca timeout") {
		t.Fatalf("a zero orca timeout must be refused, got %v", err)
	}
}

// The target bots may live on another Orca server (`--on orca.sbx`). It is a
// setting, and the daemon can also discover it; empty means "discover".
func TestOrcaOnComesFromFlagOrEnvironment(t *testing.T) {
	base := map[string]string{
		EnvURL:          "wss://relay.example.com/device/ws",
		EnvClientID:     "id",
		EnvClientSecret: "secret",
	}
	cfg, err := Load(Flags{}, env(base))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OrcaOn != "" {
		t.Fatalf("OrcaOn defaults to empty (discover), got %q", cfg.OrcaOn)
	}

	cfg, err = Load(Flags{}, env(withKV(base, EnvOrcaOn, "orca.sbx")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OrcaOn != "orca.sbx" {
		t.Fatalf("OrcaOn = %q", cfg.OrcaOn)
	}

	cfg, err = Load(Flags{OrcaOn: "orca.other"}, env(withKV(base, EnvOrcaOn, "orca.sbx")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OrcaOn != "orca.other" {
		t.Fatalf("the flag must win, got %q", cfg.OrcaOn)
	}
}

func withKV(base map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(base)+1)
	for k, v := range base {
		out[k] = v
	}
	out[key] = value
	return out
}

// decide needs both Agent Auth values, and the origin must be exact HTTPS
// (plain HTTP only on a loopback host).
func TestAgentAuthSettings(t *testing.T) {
	base := map[string]string{
		EnvURL: "wss://relay.example.com/device/ws", EnvClientID: "id", EnvClientSecret: "secret", EnvStateDir: "/tmp/relay-state",
	}
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	cfg, err := Load(Flags{}, env(base))
	if err != nil || cfg.DecideEnabled() {
		t.Fatalf("without Agent Auth decide must be off: %+v %v", cfg.DecideEnabled(), err)
	}
	cfg, err = Load(Flags{}, env(with(map[string]string{EnvAgentAuthOrigin: "https://approval.example.com", EnvAgentAuthApprover: "owner-subject"})))
	if err != nil || !cfg.DecideEnabled() || cfg.AgentAuthApprover != "owner-subject" {
		t.Fatalf("Load = %+v %v", cfg, err)
	}
	if _, err := Load(Flags{}, env(with(map[string]string{EnvAgentAuthOrigin: "http://127.0.0.1:8787", EnvAgentAuthApprover: "owner"}))); err != nil {
		t.Fatalf("a local Agent Auth over http on loopback is allowed: %v", err)
	}
	for _, bad := range []map[string]string{
		{EnvAgentAuthOrigin: "https://approval.example.com"},
		{EnvAgentAuthApprover: "owner"},
		{EnvAgentAuthOrigin: "http://approval.example.com", EnvAgentAuthApprover: "owner"},
		{EnvAgentAuthOrigin: "https://approval.example.com/device", EnvAgentAuthApprover: "owner"},
		{EnvAgentAuthOrigin: "approval.example.com", EnvAgentAuthApprover: "owner"},
	} {
		if _, err := Load(Flags{}, env(with(bad))); err == nil || !strings.Contains(err.Error(), "AGENT_AUTH_") {
			t.Errorf("%v: err = %v", bad, err)
		}
	}
}

// Agent Auth's own scripts read the unprefixed AGENT_AUTH_ORIGIN. A value set
// for them, alone or with AGENT_AUTH_APPROVER, neither stops the daemon from
// starting nor turns decide on.
func TestUnprefixedAgentAuthVariablesAreNotRead(t *testing.T) {
	for _, extra := range []map[string]string{
		{"AGENT_AUTH_ORIGIN": "https://approval.example.com"},
		{"AGENT_AUTH_ORIGIN": "https://approval.example.com", "AGENT_AUTH_APPROVER": "owner-subject"},
	} {
		values := map[string]string{
			EnvURL: "wss://relay.example.com/device/ws", EnvClientID: "id", EnvClientSecret: "secret", EnvStateDir: "/tmp/relay-state",
		}
		for k, v := range extra {
			values[k] = v
		}
		cfg, err := Load(Flags{}, env(values))
		if err != nil || cfg.DecideEnabled() {
			t.Fatalf("%v: decide = %v, err = %v; want it off and no error", extra, cfg.DecideEnabled(), err)
		}
	}
}

func TestBriefingCallerSetting(t *testing.T) {
	base := map[string]string{
		EnvURL: "wss://relay.example.com/device/ws", EnvClientID: "id", EnvClientSecret: "secret", EnvStateDir: "/tmp/relay-state",
	}
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	cfg, err := Load(Flags{}, env(base))
	if err != nil || cfg.BriefingCaller != "" {
		t.Fatalf("briefing caller defaults to empty: %q %v", cfg.BriefingCaller, err)
	}
	cfg, err = Load(Flags{}, env(with(map[string]string{EnvBriefingCaller: "ws:stub:agent-briefing/briefing"})))
	if err != nil || cfg.BriefingCaller != "ws:stub:agent-briefing/briefing" {
		t.Fatalf("from environment = %q %v", cfg.BriefingCaller, err)
	}
	cfg, err = Load(Flags{BriefingCaller: "ws:other:agent-briefing/briefing"}, env(with(map[string]string{EnvBriefingCaller: "ws:stub:agent-briefing/briefing"})))
	if err != nil || cfg.BriefingCaller != "ws:other:agent-briefing/briefing" {
		t.Fatalf("flag must win = %q %v", cfg.BriefingCaller, err)
	}
	for _, bad := range []string{" ", "\t", "ws:stub", "ws:stub/", "/briefing", "a/b/c", "ws:stub /briefing", "ws:stub/briefing ", "ws:stub\t/briefing"} {
		if _, err := Load(Flags{}, env(with(map[string]string{EnvBriefingCaller: bad}))); err == nil || !strings.Contains(err.Error(), EnvBriefingCaller) {
			t.Errorf("environment %q: err = %v, want an error naming %s", bad, err, EnvBriefingCaller)
		}
		if _, err := Load(Flags{BriefingCaller: bad}, env(base)); err == nil || !strings.Contains(err.Error(), EnvBriefingCaller) {
			t.Errorf("flag %q: err = %v, want an error naming %s", bad, err, EnvBriefingCaller)
		}
	}
}
