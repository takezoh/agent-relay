// Package tools holds the pure rules for the Orca device's tools:
// MCP tool definitions, argument parsing, projection of Orca answers and the
// size limit of a CallToolResult.
package tools

import "encoding/json"

// Tool names.
const (
	ToolListItems = "list_items"
	ToolGetItem   = "get_item"
	ToolGetWorker = "get_worker"
)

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
        "description": "Item statuses to read; default all four open statuses."
      },
      "closed_since": {
        "type": "string",
        "format": "date-time",
        "description": "Also list items closed, done or canceled at or after this RFC 3339 time."
      },
      "limit": {
        "type": "integer",
        "minimum": 1,
        "maximum": 100,
        "default": 50,
        "description": "Items per bot and per status group."
      },
      "worker_waits": {
        "type": "boolean",
        "description": "Also say for each running worker whether it waits on a human (waiting_on_human: yes, no or unknown, as get_worker answers it)."
      }
    }
  },
  "annotations": {"readOnlyHint": true}
}`

const getItemDefinition = `{
  "name": "get_item",
  "title": "Get bot item",
  "description": "Read one Orca item owned by the named bot, with its description and recent events. Read-only.",
  "inputSchema": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "bot": {"type": "string", "description": "Bot Agent id."},
      "item": {"type": "integer", "minimum": 1, "description": "Item number on this computer."},
      "after_event": {
        "type": "string",
        "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$",
        "description": "Read events after this event id."
      }
    },
    "required": ["bot", "item"]
  },
  "annotations": {"readOnlyHint": true}
}`

const getWorkerDefinition = `{
  "name": "get_worker",
  "title": "Get worker state",
  "description": "Read one Orca worker's state, stage, liveness, agent status and whether it waits on a human (waiting_on_human: yes, no or unknown), by dispatch id. Read-only.",
  "inputSchema": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "bot": {"type": "string", "description": "Bot Agent id."},
      "dispatch": {
        "type": "string",
        "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$",
        "description": "The worker's dispatch id."
      }
    },
    "required": ["bot", "dispatch"]
  },
  "annotations": {"readOnlyHint": true}
}`

// decisionsSchema is the decisions array schema decide and answer share.
const decisionsSchema = `{
        "type": "array",
        "minItems": 1,
        "maxItems": 20,
        "description": "One entry per item: the question event it answers and one answer per ask.",
        "items": {
          "type": "object",
          "additionalProperties": false,
          "properties": {
            "bot": {"type": "string", "description": "Bot Agent id."},
            "item": {"type": "integer", "minimum": 1, "description": "Item number on this computer."},
            "question_event": {"type": "string", "description": "question.event_id from list_items."},
            "answers": {
              "type": "array",
              "minItems": 1,
              "items": {
                "type": "object",
                "additionalProperties": false,
                "properties": {
                  "ask": {"type": "integer", "minimum": 0, "description": "Index in question.decisions."},
                  "choices": {"type": "array", "minItems": 1, "items": {"type": "string"}, "description": "Reply labels; more than one only for a multi ask."}
                },
                "required": ["ask", "choices"]
              }
            }
          },
          "required": ["bot", "item", "question_event", "answers"]
        }
      }`

const decisionsProperty = `"decisions": ` + decisionsSchema

const decideDefinition = `{
  "name": "decide",
  "title": "Pass the owner's answers to bots",
  "description": "Freeze the owner's answers to Needs-you questions in Agent Auth and return the approval URL the owner opens. Once the owner approves, the device sends each bot its answer, even if nobody calls again. With approval_id instead, report that approval's status and per-item results. Nothing is sent during a call.",
  "inputSchema": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      ` + decisionsProperty + `,
      "approval_id": {"type": "string", "description": "An approval id a decide call returned."}
    }
  },
  "annotations": {"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true}
}`

const answerDefinition = `{
  "name": "answer",
  "title": "Send the owner's answers from Agent Briefing's screen",
  "description": "Send the owner's answers from Agent Briefing's screen to the bots at once, without an Agent Auth approval. Only Agent Briefing's device may call this tool; other callers get forbidden.",
  "inputSchema": {
    "type": "object",
    "additionalProperties": false,
    "required": ["decisions"],
    "properties": {
      ` + decisionsProperty + `
    }
  }
}`

// Definitions returns the device's MCP Tool definitions in hello.tools order:
// the three reads, decide when the device can reach Agent Auth, and answer
// when decide is on and Agent Briefing's caller is configured.
func Definitions(withDecide, withAnswer bool) []json.RawMessage {
	definitions := []json.RawMessage{
		json.RawMessage(listItemsDefinition),
		json.RawMessage(getItemDefinition),
		json.RawMessage(getWorkerDefinition),
	}
	if withDecide {
		definitions = append(definitions, json.RawMessage(decideDefinition))
		if withAnswer {
			definitions = append(definitions, json.RawMessage(answerDefinition))
		}
	}
	return definitions
}
