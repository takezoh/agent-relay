package orca

import (
	"fmt"
	"strings"
)

// OwnTool is one of a bot's own tools from `orca bot tools --bot <name> --json`.
// Only the fields the decision needs are read.
type OwnTool struct {
	Name string
	URL  string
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

// PlanTool decides what to do with the registration of name at toolURL, given
// the bot's own tools. It is pure: the side effects are in EnsureTool.
//
// A tool whose URL cannot be read counts as a different URL, so it is registered
// again; that is safe, and it is the only way a stale URL gets corrected.
func PlanTool(own []OwnTool, name, toolURL string) ToolAction {
	for _, tool := range own {
		if tool.Name != name {
			continue
		}
		if tool.URL == toolURL {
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
		own = append(own, OwnTool{Name: strings.TrimSpace(row.Name), URL: url})
	}
	return own, nil
}
