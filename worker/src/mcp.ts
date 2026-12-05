/**
 * The MCP surface, kept separate from HTTP so the JSON-RPC shapes are testable.
 *
 * Transport: Streamable HTTP, one JSON-RPC message per POST /mcp, answered with
 * `application/json` (no SSE stream is opened; GET /mcp is refused by routing).
 * Muse's connector needs `initialize`, `tools/list` and `tools/call`.
 */

import { TOOL_DEFINITIONS, callTool, type ToolContext, type ToolResult } from "./tools.js";

export const MCP_PROTOCOL_VERSION = "2025-06-18";
export const SUPPORTED_PROTOCOL_VERSIONS: readonly string[] = ["2025-06-18", "2025-03-26"];

export const SERVER_INFO = Object.freeze({
  name: "muse-orca-bridge",
  version: "0.2.0",
  title: "Muse <-> Orca Bots bridge",
});

export type JsonRpcId = string | number | null;

export interface JsonRpcRequest {
  jsonrpc?: string;
  id?: JsonRpcId;
  method?: string;
  params?: Record<string, unknown>;
}

export type JsonRpcResponse = Record<string, unknown>;

/**
 * Handle one JSON-RPC message. Returns the response object, or `null` for a
 * notification (no id) that needs no answer.
 */
export async function handleJsonRpc(
  message: JsonRpcRequest,
  ctx: ToolContext,
): Promise<JsonRpcResponse | null> {
  if (!message || typeof message !== "object") {
    return rpcError(null, -32600, "Invalid Request");
  }
  if (message.jsonrpc !== undefined && message.jsonrpc !== "2.0") {
    return rpcError(message.id ?? null, -32600, 'Invalid Request: jsonrpc must be "2.0"');
  }
  const method = message.method;
  const isNotification = message.id === undefined || message.id === null;
  if (typeof method !== "string") {
    // A request without a method is not a notification: answer with an error.
    return rpcError(message.id ?? null, -32600, "Invalid Request: method");
  }

  switch (method) {
    case "initialize":
      if (isNotification) return null;
      return rpcResult(message.id ?? null, {
        protocolVersion: MCP_PROTOCOL_VERSION,
        capabilities: { tools: { listChanged: false } },
        serverInfo: SERVER_INFO,
      });

    case "notifications/initialized":
    case "notifications/cancelled":
      return null;

    case "ping":
      return isNotification ? null : rpcResult(message.id ?? null, {});

    case "tools/list":
      if (isNotification) return null;
      return rpcResult(message.id ?? null, {
        tools: TOOL_DEFINITIONS.map((tool) => ({
          name: tool.name,
          title: tool.title,
          description: tool.description,
          inputSchema: tool.inputSchema,
        })),
      });

    case "tools/call": {
      if (isNotification) return null;
      const params = message.params ?? {};
      const name = typeof params.name === "string" ? params.name : "";
      const args =
        params.arguments && typeof params.arguments === "object" && !Array.isArray(params.arguments)
          ? (params.arguments as Record<string, unknown>)
          : {};
      const result: ToolResult = await callTool(name, args, ctx);
      return rpcResult(message.id ?? null, {
        content: [{ type: "text", text: result.text }],
        structuredContent: result.structured,
        isError: result.isError,
      });
    }

    default:
      return isNotification
        ? null
        : rpcError(message.id ?? null, -32601, `Method not found: ${method}`);
  }
}

export function rpcResult(id: JsonRpcId, result: Record<string, unknown>): JsonRpcResponse {
  return { jsonrpc: "2.0", id, result };
}

export function rpcError(
  id: JsonRpcId,
  code: number,
  message: string,
  data?: unknown,
): JsonRpcResponse {
  return {
    jsonrpc: "2.0",
    id,
    error: data === undefined ? { code, message } : { code, message, data },
  };
}

export type ParseBodyResult =
  | { ok: true; message: JsonRpcRequest }
  | { ok: false; response: JsonRpcResponse };

export function parseJsonRpcBody(body: string): ParseBodyResult {
  if (typeof body !== "string" || body.trim() === "") {
    return { ok: false, response: rpcError(null, -32700, "Parse error: empty body") };
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return { ok: false, response: rpcError(null, -32700, "Parse error") };
  }
  if (Array.isArray(parsed)) {
    return {
      ok: false,
      response: rpcError(null, -32600, "Batch requests are not supported"),
    };
  }
  if (!parsed || typeof parsed !== "object") {
    return { ok: false, response: rpcError(null, -32600, "Invalid Request") };
  }
  return { ok: true, message: parsed as JsonRpcRequest };
}
