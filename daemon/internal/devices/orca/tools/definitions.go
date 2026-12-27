// Package tools holds the pure rules for the Orca device's tool: its MCP tool
// definition, argument parsing, projection of Orca answers and the size limit
// of a CallToolResult.
package tools

import "encoding/json"

// ToolListItems is the Orca device's one tool.
const ToolListItems = "list_items"

const listItemsDefinition = `{
  "name": "list_items",
  "title": "List bot items",
  "description": "List the items of the Orca bots this device declares, with their Needs-you questions, workers and pull requests. Read-only.",
  "inputSchema": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "bots": {
        "type": "array",
        "minItems": 1,
        "maxItems": 50,
        "uniqueItems": true,
        "items": {"type": "string", "minLength": 1},
        "description": "Bot Agent ids to read; default every bot this device declares."
      },
      "statuses": {
        "type": "array",
        "minItems": 1,
        "maxItems": 4,
        "uniqueItems": true,
        "items": {"type": "string", "enum": ["needs_you", "in_progress", "waiting", "planned"]},
        "description": "Item statuses to read; default all four open statuses. At most 50 items per bot and status group."
      },
      "closed_since": {
        "type": "string",
        "format": "date-time",
        "description": "Also list items closed, done or canceled at or after this RFC 3339 time."
      },
      "worker_waits": {
        "type": "boolean",
        "description": "Also say for each running worker whether it waits on a human (waiting_on_human: yes, no or unknown, by Orca's rule that an agent blocked or waiting needs a person)."
      }
    }
  },
  "annotations": {"readOnlyHint": true}
}`

// Definitions returns the device's MCP Tool definitions in hello.tools order.
func Definitions() []json.RawMessage {
	return []json.RawMessage{json.RawMessage(listItemsDefinition)}
}
