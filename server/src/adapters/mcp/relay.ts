/**
 * MCP tools <-> router operations. Pure.
 *
 * Shared operation definitions. Remote MCP handles handoffs with its Access
 * identity and sends the ordinary operations to the router.
 */

import tools from "../../../../protocol/tools.json";
import { isAgentOp, isHandoffOp, type AgentOp, type CallError } from "../../contract/frames.js";
import type { ToolDefinition, ToolResult } from "./jsonrpc.js";

const definitions: readonly ToolDefinition[] = tools;
export const TOOLS = definitions.filter(tool => !isHandoffOp(tool.name));
export const HANDOFF_TOOLS = definitions.filter(tool => isHandoffOp(tool.name));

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
