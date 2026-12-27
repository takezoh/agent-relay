// Package config loads and validates the daemon's settings.
//
// Validation happens at this boundary: a configuration that cannot work is
// rejected before any connection or CLI call, and the Service Token's value is
// never written to logs or JSON (Secret prints as [redacted]).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
)

// HostHeader is the WebSocket handshake header that carries HostName. The Worker
// folds it into the device id, so several computers may share one Service Token.
const HostHeader = "X-Relay-Host"

// Defaults used when neither a flag nor an environment variable says otherwise.
const (
	DefaultMCPAddr     = "127.0.0.1:8765"
	DefaultHeartbeat   = 30 * time.Second
	DefaultSnapshotTTL = 5 * time.Minute
	DefaultSendTimeout = 120 * time.Second
	// DefaultOrcaTimeout bounds every orca CLI call that is not a send. A CLI
	// answers in milliseconds; the bound exists so the desktop app (Orca.exe)
	// pointed at by ORCA_BIN cannot hang the daemon.
	DefaultOrcaTimeout   = 20 * time.Second
	DefaultReconnectBase = 1 * time.Second
	DefaultReconnectMax  = 60 * time.Second
	DefaultToolName      = "agent_relay"
	// DefaultSendType is `orca orchestration send --type`. The daemon does not
	// rank the values (question / handoff / ...); the deployment chooses.
	DefaultSendType        = "question"
	DefaultAgentTokensName = "agent-tokens.json"
	DefaultStateDirName    = "agent-relay"
)

// Environment variable names. They are documented in README.md. No legacy
// MUSE_BRIDGE_* alias is kept: the daemon has never been deployed under the old
// name, so there is nothing to stay compatible with.
const (
	EnvURL          = "AGENT_RELAY_WS_URL"
	EnvDeviceName   = "AGENT_RELAY_DEVICE_NAME"
	EnvHostName     = "AGENT_RELAY_HOST_NAME"
	EnvClientID     = "AGENT_RELAY_CLIENT_ID"
	EnvClientSecret = "AGENT_RELAY_CLIENT_SECRET"
	EnvTokenFile    = "AGENT_RELAY_TOKEN_FILE"
	EnvStateDir     = "AGENT_RELAY_STATE_DIR"
	EnvOrcaBin      = "ORCA_BIN"
	EnvOrcaOn       = "AGENT_RELAY_ORCA_ON"
	EnvOrcaFrom     = "AGENT_RELAY_ORCA_FROM"
	EnvMCPAddr      = "AGENT_RELAY_MCP_ADDR"
	EnvToolName     = "AGENT_RELAY_MCP_TOOL_NAME"
	EnvSendType     = "AGENT_RELAY_SEND_TYPE"
	EnvOrcaTargets  = "AGENT_RELAY_ORCA_TARGETS"
	// Agent Auth (decide). The daemon calls it with its own Service Token. The
	// names carry the daemon's prefix: Agent Auth's own scripts read
	// AGENT_AUTH_ORIGIN, and a value set for them must not turn decide on or
	// stop the daemon from starting.
	EnvAgentAuthOrigin   = "AGENT_RELAY_AGENT_AUTH_ORIGIN"
	EnvAgentAuthApprover = "AGENT_RELAY_AGENT_AUTH_APPROVER"
	// EnvBriefingCaller is the exact Agent address allowed to call answer.
	// Empty leaves answer undeclared; when set it must be <device>/<agent>
	// with no whitespace.
	EnvBriefingCaller = "AGENT_RELAY_BRIEFING_CALLER"
)

// Secret is a string that is never rendered by String, GoString or JSON.
type Secret struct {
	v string
}

// NewSecret wraps a value so it cannot leak through fmt.
func NewSecret(v string) Secret { return Secret{v: v} }

// Value reveals the secret. Call it only where the value is consumed.
func (s Secret) Value() string { return s.v }

// Set reports whether a value was configured.
func (s Secret) Set() bool { return s.v != "" }

// String implements fmt.Stringer without exposing the value.
func (s Secret) String() string { return "[redacted]" }

// GoString implements fmt.GoStringer without exposing the value.
func (s Secret) GoString() string { return "[redacted]" }

// MarshalJSON keeps the value out of any accidental JSON dump.
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// Token is a Cloudflare Access Service Token pair.
type Token struct {
	ClientID     Secret
	ClientSecret Secret
}

// Present reports whether a complete pair was configured.
func (t Token) Present() bool { return t.ClientID.Set() && t.ClientSecret.Set() }

// Headers returns the Access Service Token headers. The value stays in memory.
func (t Token) Headers() map[string]string {
	if !t.Present() {
		return nil
	}
	return map[string]string{
		"CF-Access-Client-Id":     t.ClientID.Value(),
		"CF-Access-Client-Secret": t.ClientSecret.Value(),
	}
}

// TokenDocument is the on-disk form of a Service Token. It exists so the
// token can be kept outside the environment (a file with mode 0600).
type TokenDocument struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// Config is the daemon's resolved configuration.
type Config struct {
	// WorkerURL is the Worker's /device/ws endpoint.
	WorkerURL string
	// DeviceName is a human label; the device id itself comes from the token.
	DeviceName string
	// HostName is the stable name of this computer, sent in HostHeader. It is
	// part of the device id, so it must not change between runs. Lower-case.
	HostName string
	// Token authenticates the device. Empty means "not configured".
	Token Token
	// TokenSource records where the token came from ("environment", "file:...").
	TokenSource string
	// StateDir holds the bots' Local MCP tokens and other local state.
	StateDir string
	// OrcaBin is the Orca CLI executable (never a shell string).
	OrcaBin string
	// OrcaOn is the Orca server that owns the target bots (`--on <server>`,
	// e.g. "orca.sbx"). Empty means discovery from `bot list --json` or the
	// send error.
	OrcaOn string
	// OrcaFrom is the sender handle passed as `--from`.
	OrcaFrom string
	// MCPAddr is the loopback address of the Local MCP server.
	MCPAddr string
	// AgentTokensPath holds one Local MCP token per bot (mode 0600).
	AgentTokensPath string
	// ToolName is the fixed name registered with `orca bot tools add`.
	ToolName string
	// SendType is `orca orchestration send --type` (default "question").
	SendType string
	// OrcaTargetsPath is the JSON file naming the executors (see targets.go).
	// Empty means the single local Orca, as before.
	OrcaTargetsPath string
	// AgentAuthOrigin is Agent Auth's exact origin; with AgentAuthApprover it
	// enables decide. Both empty leaves decide undeclared.
	AgentAuthOrigin string
	// AgentAuthApprover is the owner's Access subject, the human who approves.
	AgentAuthApprover string
	// BriefingCaller is the exact Agent address of Agent Briefing allowed to
	// call answer. Empty leaves answer undeclared.
	BriefingCaller string

	Heartbeat     time.Duration
	SnapshotTTL   time.Duration
	SendTimeout   time.Duration
	OrcaTimeout   time.Duration
	ReconnectBase time.Duration
	ReconnectMax  time.Duration
}

// Flags are the command-line overrides; zero values fall through to the
// environment and then to the defaults.
type Flags struct {
	URL               string
	DeviceName        string
	HostName          string
	TokenFile         string
	StateDir          string
	OrcaBin           string
	OrcaOn            string
	OrcaFrom          string
	MCPAddr           string
	ToolName          string
	SendType          string
	OrcaTargets       string
	AgentAuthOrigin   string
	AgentAuthApprover string
	BriefingCaller    string
	Heartbeat         time.Duration
	SnapshotTTL       time.Duration
	SendTimeout       time.Duration
	OrcaTimeout       time.Duration
	ReconnectBase     time.Duration
	ReconnectMax      time.Duration
}

// Load resolves flags, then environment, then defaults, and validates the
// result. getenv is injected so tests never touch the real environment.
func Load(flags Flags, getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	pick := func(flagValue, envName string) string {
		if strings.TrimSpace(flagValue) != "" {
			return strings.TrimSpace(flagValue)
		}
		return strings.TrimSpace(getenv(envName))
	}

	cfg := Config{
		WorkerURL:         pick(flags.URL, EnvURL),
		DeviceName:        pick(flags.DeviceName, EnvDeviceName),
		HostName:          strings.ToLower(pick(flags.HostName, EnvHostName)),
		OrcaBin:           firstNonEmpty(flags.OrcaBin, getenv(EnvOrcaBin), "orca"),
		OrcaOn:            pick(flags.OrcaOn, EnvOrcaOn),
		OrcaFrom:          pick(flags.OrcaFrom, EnvOrcaFrom),
		MCPAddr:           firstNonEmpty(flags.MCPAddr, getenv(EnvMCPAddr), DefaultMCPAddr),
		ToolName:          firstNonEmpty(flags.ToolName, getenv(EnvToolName), DefaultToolName),
		SendType:          firstNonEmpty(flags.SendType, getenv(EnvSendType), DefaultSendType),
		OrcaTargetsPath:   pick(flags.OrcaTargets, EnvOrcaTargets),
		AgentAuthOrigin:   pick(flags.AgentAuthOrigin, EnvAgentAuthOrigin),
		AgentAuthApprover: pick(flags.AgentAuthApprover, EnvAgentAuthApprover),
		BriefingCaller:    briefingCaller(flags.BriefingCaller, getenv(EnvBriefingCaller)),
		Heartbeat:         firstDuration(flags.Heartbeat, DefaultHeartbeat),
		SnapshotTTL:       firstDuration(flags.SnapshotTTL, DefaultSnapshotTTL),
		SendTimeout:       firstDuration(flags.SendTimeout, DefaultSendTimeout),
		OrcaTimeout:       firstDuration(flags.OrcaTimeout, DefaultOrcaTimeout),
		ReconnectBase:     firstDuration(flags.ReconnectBase, DefaultReconnectBase),
		ReconnectMax:      firstDuration(flags.ReconnectMax, DefaultReconnectMax),
	}

	stateDir := pick(flags.StateDir, EnvStateDir)
	if stateDir == "" {
		stateDir = DefaultStateDir()
	}
	cfg.StateDir = stateDir
	cfg.AgentTokensPath = filepath.Join(stateDir, DefaultAgentTokensName)

	if cfg.DeviceName == "" {
		if host, err := os.Hostname(); err == nil {
			cfg.DeviceName = host
		}
	}
	// The host name falls back to the OS name. A name the Worker would refuse
	// stays as it is, so Validate reports it and points at the variable to set.
	if cfg.HostName == "" {
		if host, err := os.Hostname(); err == nil {
			cfg.HostName = strings.ToLower(strings.TrimSpace(host))
		}
	}

	token, source, err := loadToken(pick(flags.TokenFile, EnvTokenFile), getenv)
	if err != nil {
		return cfg, err
	}
	cfg.Token = token
	cfg.TokenSource = source

	cfg.WorkerURL = NormalizeWorkerURL(cfg.WorkerURL)
	return cfg, cfg.Validate()
}

// NormalizeWorkerURL adds the default /device/ws path when the URL has none.
func NormalizeWorkerURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/device/ws"
	}
	return u.String()
}

// DefaultStateDir is the per-user state directory.
func DefaultStateDir() string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, DefaultStateDirName)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func firstDuration(v, fallback time.Duration) time.Duration {
	if v <= 0 {
		return fallback
	}
	return v
}

func loadToken(tokenFile string, getenv func(string) string) (Token, string, error) {
	envID := strings.TrimSpace(getenv(EnvClientID))
	envSecret := strings.TrimSpace(getenv(EnvClientSecret))

	if tokenFile != "" && (envID != "" || envSecret != "") {
		return Token{}, "", errors.New("set either " + EnvTokenFile + " or " + EnvClientID + "/" + EnvClientSecret + ", not both")
	}
	if tokenFile != "" {
		doc, err := ReadTokenFile(tokenFile)
		if err != nil {
			return Token{}, "", err
		}
		return Token{ClientID: NewSecret(doc.ClientID), ClientSecret: NewSecret(doc.ClientSecret)},
			"file:" + tokenFile, nil
	}
	if envID == "" && envSecret == "" {
		return Token{}, "", nil
	}
	if envID == "" || envSecret == "" {
		return Token{}, "", errors.New(EnvClientID + " and " + EnvClientSecret + " must be set together")
	}
	return Token{ClientID: NewSecret(envID), ClientSecret: NewSecret(envSecret)}, "environment", nil
}

// ReadTokenFile reads a 0600 JSON token file and refuses loose permissions on
// Unix (a token readable by other accounts is a leaked token).
func ReadTokenFile(path string) (TokenDocument, error) {
	var doc TokenDocument
	info, err := os.Stat(path)
	if err != nil {
		return doc, fmt.Errorf("token file: %w", err)
	}
	if info.IsDir() {
		return doc, fmt.Errorf("token file %s is a directory", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return doc, fmt.Errorf("token file %s is mode %04o; chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return doc, fmt.Errorf("token file: %w", err)
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return doc, fmt.Errorf("token file %s: %w", path, err)
	}
	if strings.TrimSpace(doc.ClientID) == "" || strings.TrimSpace(doc.ClientSecret) == "" {
		return doc, fmt.Errorf("token file %s needs client_id and client_secret", path)
	}
	return doc, nil
}

// Validate collects every problem instead of reporting only the first, so
// `doctor` can show the whole list.
func (c Config) Validate() error {
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }

	if c.WorkerURL == "" {
		add("%s is required (e.g. wss://relay.example.com/device/ws)", EnvURL)
	} else {
		u, err := url.Parse(c.WorkerURL)
		switch {
		case err != nil:
			add("worker URL %q is not a URL: %v", c.WorkerURL, err)
		case u.Scheme != "wss" && u.Scheme != "ws":
			add("worker URL %q must use wss:// (or ws:// for a local Worker)", c.WorkerURL)
		case u.Host == "":
			add("worker URL %q has no host", c.WorkerURL)
		}
	}

	if c.Token.ClientID.Set() != c.Token.ClientSecret.Set() {
		add("Service Token needs both client id and client secret")
	}

	if !hostNamePattern.MatchString(c.HostName) {
		add("host name %q must be 1-63 letters, digits, '.', '_' or '-', starting and ending with a letter or digit; set %s", c.HostName, EnvHostName)
	}

	if c.MCPAddr == "" {
		add("Local MCP address is empty")
	} else if host, _, err := net.SplitHostPort(c.MCPAddr); err != nil {
		add("Local MCP address %q must be host:port: %v", c.MCPAddr, err)
	} else if !isLoopbackHost(host) {
		add("Local MCP address %q must be loopback (127.0.0.1); the server is not exposed to the network", c.MCPAddr)
	}

	if c.StateDir == "" {
		add("state directory is empty")
	}

	if (c.AgentAuthOrigin == "") != (c.AgentAuthApprover == "") {
		add("set %s and %s together (decide needs both), or neither", EnvAgentAuthOrigin, EnvAgentAuthApprover)
	}
	if c.AgentAuthOrigin != "" && !exactOrigin(c.AgentAuthOrigin) {
		add("%s %q must be an exact https:// origin with no path (http:// only for localhost)", EnvAgentAuthOrigin, c.AgentAuthOrigin)
	}
	if c.BriefingCaller != "" && !validBriefingCaller(c.BriefingCaller) {
		add("%s must be an Agent address <device>/<agent> with no whitespace", EnvBriefingCaller)
	}
	if strings.TrimSpace(c.OrcaBin) == "" {
		add("ORCA_BIN is empty")
	}
	if c.Heartbeat <= 0 {
		add("heartbeat must be positive")
	}
	if c.SendTimeout <= 0 {
		add("send timeout must be positive")
	}
	if c.OrcaTimeout <= 0 {
		add("orca timeout must be positive")
	}
	if c.ReconnectBase <= 0 || c.ReconnectMax <= 0 {
		add("reconnect delays must be positive")
	}
	if c.ReconnectMax < c.ReconnectBase {
		add("reconnect max delay is smaller than the base delay")
	}
	if strings.TrimSpace(c.SendType) == "" {
		add("%s is empty", EnvSendType)
	}
	if c.ToolName != "" && strings.Contains(c.ToolName, "-") {
		// Orca normalises '-' to '_' in tool namespace; keep the configured
		// name identical to what the bot sees.
		add("tool name %q must not contain '-' (Orca normalises it to '_')", c.ToolName)
	}
	return errors.Join(problems...)
}

// hostNamePattern is the Worker's rule (server/src/core/auth.ts), kept in step with it.
var hostNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$`)

// IsUUID reports whether s looks like a lowercase or uppercase UUID.
func IsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			isDigit := r >= '0' && r <= '9'
			isHex := (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
			if !isDigit && !isHex {
				return false
			}
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// EnsureStateDir creates the state directory with mode 0700 and returns it.
func (c Config) EnsureStateDir() (string, error) {
	if err := os.MkdirAll(c.StateDir, 0o700); err != nil {
		return "", fmt.Errorf("state directory %s: %w", c.StateDir, err)
	}
	return c.StateDir, nil
}

// Redact hides a token-like value in diagnostics.
func Redact(value string) string {
	if value == "" {
		return ""
	}
	return "[redacted]"
}

// DecideEnabled reports whether decide is configured.
func (c Config) DecideEnabled() bool { return c.AgentAuthOrigin != "" && c.AgentAuthApprover != "" }

// briefingCaller takes the flag when set, else the environment variable,
// without trimming: the setting is compared exactly and whitespace is refused.
func briefingCaller(flagValue, envValue string) string {
	if flagValue != "" {
		return flagValue
	}
	return envValue
}

// validBriefingCaller requires exactly one slash with both parts non-empty
// and no whitespace anywhere.
func validBriefingCaller(value string) bool {
	if strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return false
	}
	device, agent, ok := strings.Cut(value, "/")
	return ok && device != "" && agent != "" && !strings.Contains(agent, "/")
}

// exactOrigin accepts scheme://host[:port] with nothing after it: https, or
// http on a loopback host for a local Agent Auth.
func exactOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackHost(u.Hostname())
	}
	return false
}
