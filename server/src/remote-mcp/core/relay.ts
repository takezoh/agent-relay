/**
 * MCP tools <-> router operations. Pure.
 *
 * The Remote MCP device has no tool semantics of its own: every tool in
 * protocol/tools.json is an `agent_call` op of the same name, and the router's
 * `agent_result` becomes the tool result.
 */

import tools from "../../../../protocol/tools.json";
import { isAgentOp, type AgentOp, type CallError } from "../../wire.js";
import type { ToolDefinition, ToolResult } from "./jsonrpc.js";

export const TOOLS: readonly ToolDefinition[] = tools as ToolDefinition[];

export function toolOp(name: string): AgentOp | null {
  return isAgentOp(name) ? name : null;
}

export function okToolResult(result: Record<string, unknown>): ToolResult {
  return { isError: false, structured: result, text: JSON.stringify(result) };
}

export function errorToolResult(error: CallError): ToolResult {
  const structured = { error };
  return { isError: true, structured, text: JSON.stringify(structured) };
}
