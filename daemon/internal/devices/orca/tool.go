package orca

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// OwnTool is one of a bot's own tools from `orca bot tools --bot <name> --json`.
// Only the fields the decision needs are read. URL is what the tool was added
// from: its URL, or for a command its program and arguments joined by spaces
// (Orca's "detail").
type OwnTool struct {
	Name string
	URL  string
}

// StdioTokenEnv is the environment variable that carries a bot's Local MCP
// token to `relayd mcp-stdio`.
const StdioTokenEnv = "AGENT_RELAY_MCP_TOKEN"

// StdioToolSource is the command registered instead of toolURL when the bot is
// given the tool through `relayd mcp-stdio` (see daemon/internal/mcpbridge):
// relayd is the daemon's path where the bot runs. It is pure.
//
// The token in toolURL's path (`/t/<token>/mcp`) moves into the tool's
// environment: Orca keeps a command source's leading KEY=VALUE words as the
// tool's environment and shows the tool as its program and arguments only
// (ShownSource), so the token is not in `bot tools` lists or detail. The
// arguments carry the endpoint without the token and the token's fingerprint,
// so a new token still changes what Orca shows and PlanTool replaces the
// registration. A relayd path with no spaces or quotes (config.ParseTargets
// checks it) reads back unchanged. A toolURL without a token path is kept in
// the arguments as given.
func StdioToolSource(relayd, toolURL string) string {
	base, token, ok := splitTokenURL(toolURL)
	if !ok {
		return relayd + " mcp-stdio --url " + toolURL
	}
	return StdioTokenEnv + "=" + token + " " + relayd + " mcp-stdio --url " + base + "/mcp --token-sha256 " + TokenFingerprint(token)
}

// TokenFingerprint is a short, one-way name for a token: the first 16 hex
// digits of its SHA-256.
func TokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

// envAssignment is a leading KEY=VALUE word of a command source.
var envAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// ShownSource is what Orca shows as a tool's detail once source is registered:
// a URL as is, a command without its leading KEY=VALUE words (Orca keeps them
// as the tool's environment). It is pure.
func ShownSource(source string) string {
	words := strings.Fields(source)
	for len(words) > 1 && envAssignment.MatchString(words[0]) {
		words = words[1:]
	}
	return strings.Join(words, " ")
}

// splitTokenURL splits http(s)://<host>/t/<token>/mcp into its base and token.
func splitTokenURL(raw string) (base, token string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" {
		return "", "", false
	}
	token, tail, found := strings.Cut(strings.TrimPrefix(u.Path, "/t/"), "/")
	if !strings.HasPrefix(u.Path, "/t/") || !found || tail != "mcp" || token == "" {
		return "", "", false
	}
	return u.Scheme + "://" + u.Host, token, true
}

// ToolAction is what EnsureTool must do for one bot.
type ToolAction int

const (
	// ToolKeep: the tool exists and points at the wanted URL. Nothing to do.
	ToolKeep ToolAction = iota
	// ToolAdd: no tool with that name. Add it.
	ToolAdd
	// ToolReplace: the tool exists at another URL. Remove it, then add it again.
	ToolReplace
)

// String renders the action for logs and tests.
func (a ToolAction) String() string {
	switch a {
	case ToolKeep:
		return "keep"
	case ToolAdd:
		return "add"
	case ToolReplace:
		return "replace"
	default:
		return fmt.Sprintf("action(%d)", int(a))
	}
}

// PlanTool decides what to do with the registration of name at toolURL (a URL,
// or a command source), given the bot's own tools, by comparing what Orca shows
// (ShownSource). It is pure: the side effects are in EnsureTool.
//
// A tool whose URL cannot be read counts as a different URL, so it is registered
// again; that is safe, and it is the only way a stale URL gets corrected.
func PlanTool(own []OwnTool, name, toolURL string) ToolAction {
	for _, tool := range own {
		if tool.Name != name {
			continue
		}
		if tool.URL == ShownSource(toolURL) {
			return ToolKeep
		}
		return ToolReplace
	}
	return ToolAdd
}

// ParseOwnTools parses `orca bot tools --bot <name> --json`. The inherited tools
// (from the bot's Claude Code or Codex setup) are ignored: the daemon only manages
// the bot's own registrations.
func ParseOwnTools(stdout []byte) ([]OwnTool, error) {
	envelope, err := ParseEnvelope(stdout)
	if err != nil {
		return nil, err
	}
	if !envelope.OK {
		msg := envelope.ErrorMessage()
		if msg == "" {
			msg = "orca refused bot tools"
		}
		return nil, fmt.Errorf("%s (code=%s)", msg, envelope.ErrorCode())
	}
	var result struct {
		Own []struct {
			Name     string `json:"name"`
			URL      string `json:"url"`
			Endpoint string `json:"endpoint"`
			Detail   string `json:"detail"`
		} `json:"own"`
	}
	if err := envelope.ResultOf(&result); err != nil {
		return nil, fmt.Errorf("orca bot tools: %w", err)
	}
	own := make([]OwnTool, 0, len(result.Own))
	for _, row := range result.Own {
		url := strings.TrimSpace(row.URL)
		if url == "" {
			url = strings.TrimSpace(row.Endpoint)
		}
		if url == "" {
			// Orca 1.4.286 reports neither field: its "detail" is the URL, or the
			// command and its arguments joined by spaces.
			url = strings.TrimSpace(row.Detail)
		}
		own = append(own, OwnTool{Name: strings.TrimSpace(row.Name), URL: url})
	}
	return own, nil
}

// ListUnavailable says whether a failed `orca bot tools --bot <name> --json` is
// a failure of the listing command only, so that the registration can go on
// without the list (EnsureTool's add-first path). It is pure.
//
// The CLI's `bot tools` is two server calls: `bots.tools.list` (the bot's own
// registrations, read from its folder) and then `bots.tools.problems`, a live
// check that starts the bot's Claude Code (or Codex) to ask each MCP server's
// status, polls for up to 30 seconds, and closes it. The command fails as a
// whole when the check fails, though the own list was read: Orca reports a
// Claude Code that did not stop in time as `runtime_error` "Claude Code tool
// check is still closing. Try again once it stops.", and a check that polls
// longer than the CLI timeout ends as a timeout. `bot tools add` and
// `bot tools rm` run no such check, so they still work.
//
// Only those two shapes qualify. Any other answer (Orca not running, an
// unknown bot, a refusal with another code, unreadable output) is returned as
// is: the add would fail the same way, or the cause is not understood.
func ListUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrTimeout) {
		return true
	}
	var cli *CLIError
	return errors.As(err, &cli) && cli.Code == "runtime_error"
}
