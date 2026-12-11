// Package protocol embeds the language-independent contract between the router
// and its devices, so the Go daemon reads the same files the TypeScript Worker
// does instead of keeping a copy:
//
//	version     the protocol revision both sides speak
//	tools.json  the tools every Agent sees (names, descriptions, input schemas)
//
// The frame schemas and fixtures in schema/ and fixtures/ are read by the tests
// on both sides (daemon/internal/wire, server/test/wire.spec.ts).
package protocol

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

//go:embed version
var versionFile string

//go:embed tools.json
var toolsJSON []byte

// Version is the protocol revision in the `version` file.
func Version() int {
	v, err := strconv.Atoi(strings.TrimSpace(versionFile))
	if err != nil {
		panic(fmt.Sprintf("protocol/version is not an integer: %q", versionFile))
	}
	return v
}

// Tool is one entry of tools.json. InputSchema is kept as raw JSON so it is
// served exactly as written.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Tools parses tools.json.
func Tools() ([]Tool, error) {
	var tools []Tool
	if err := json.Unmarshal(toolsJSON, &tools); err != nil {
		return nil, fmt.Errorf("protocol/tools.json: %w", err)
	}
	return tools, nil
}

// IsHandoffTool identifies the router operations that require an explicit grant.
func IsHandoffTool(name string) bool {
	return name == "allocate_handoff" || name == "get_handoff_status"
}

// ToolNames lists the tool names in tools.json order; they are also the
// agent_call ops.
func ToolNames() []string {
	tools, err := Tools()
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}
