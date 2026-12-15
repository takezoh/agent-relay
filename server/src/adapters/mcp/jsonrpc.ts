/**
 * The MCP surface (JSON-RPC over Streamable HTTP), kept apart from HTTP and
 * from the router so the shapes are testable on their own.
 *
 * Transport: one JSON-RPC message per POST, answered with `application/json`
 * (no SSE stream, no session id). Remote MCP clients need `initialize`,
 * `tools/list` and `tools/call`.
 */

export const MCP_PROTOCOL_VERSION = "2025-06-18";

export const SERVER_INFO = Object.freeze({ name: "agent-relay", version: "0.3.0", title: "Agent Relay" });

export type JsonRpcId = string | number | null;

export interface JsonRpcRequest {
  jsonrpc?: string;
  id?: JsonRpcId;
  method?: string;
  params?: Record<string, unknown>;
}

export type JsonRpcResponse = Record<string, unknown>;

export interface ToolDefinition {
  name: string;
  title: string;
  description: string;
  inputSchema: Record<string, unknown>;
}

export interface ToolResult {
  isError: boolean;
  structured: Record<string, unknown>;
  text: string;
}

export interface McpHandlers {
  tools: readonly ToolDefinition[];
  callTool(name: string, args: Record<string, unknown>): Promise<ToolResult>;
  /** What the handshake says this server is for; absent omits the field. */
  instructions?: string;
  events?: (method: string, params: Record<string, unknown>, id: JsonRpcId) => Promise<JsonRpcResponse>;
}

/** Handle one JSON-RPC message; null for a notification that needs no answer. */
export async function handleJsonRpc(message: JsonRpcRequest, handlers: McpHandlers): Promise<JsonRpcResponse | null> {
  if (message.jsonrpc !== undefined && message.jsonrpc !== "2.0") {
    return rpcError(message.id ?? null, -32600, 'Invalid Request: jsonrpc must be "2.0"');
  }
  const method = message.method;
  const isNotification = message.id === undefined || message.id === null;
  if (typeof method !== "string") return rpcError(message.id ?? null, -32600, "Invalid Request: method");

  switch (method) {
    case "initialize":
      if (isNotification) return null;
      return rpcResult(message.id ?? null, {
        protocolVersion: MCP_PROTOCOL_VERSION,
        capabilities: { tools: { listChanged: false }, ...(handlers.events ? { events: {} } : {}) },
        serverInfo: SERVER_INFO,
        ...(handlers.instructions ? { instructions: handlers.instructions } : {}),
      });
    case "notifications/initialized":
    case "notifications/cancelled":
      return null;
    case "ping":
      return isNotification ? null : rpcResult(message.id ?? null, {});
    case "tools/list":
      if (isNotification) return null;
      return rpcResult(message.id ?? null, { tools: handlers.tools });
    case "tools/call": {
      if (isNotification) return null;
      const params = message.params ?? {};
      const name = typeof params.name === "string" ? params.name : "";
      const args =
        params.arguments && typeof params.arguments === "object" && !Array.isArray(params.arguments)
          ? (params.arguments as Record<string, unknown>)
          : {};
      const result = await handlers.callTool(name, args);
      return rpcResult(message.id ?? null, {
        content: [{ type: "text", text: result.text }],
        structuredContent: result.structured,
        isError: result.isError,
      });
    }
    default:
      if (!isNotification && handlers.events && method.startsWith("events/")) {
        return handlers.events(method, message.params ?? {}, message.id ?? null);
      }
      return isNotification ? null : rpcError(message.id ?? null, -32601, `Method not found: ${method}`);
  }
}

export function rpcResult(id: JsonRpcId, result: Record<string, unknown>): JsonRpcResponse {
  return { jsonrpc: "2.0", id, result };
}

export function rpcError(id: JsonRpcId, code: number, message: string, data?: Record<string, unknown>): JsonRpcResponse {
  return { jsonrpc: "2.0", id, error: { code, message, ...(data ? { data } : {}) } };
}

export function parseJsonRpcBody(body: string): { ok: true; message: JsonRpcRequest } | { ok: false; response: JsonRpcResponse } {
  if (body.trim() === "") return { ok: false, response: rpcError(null, -32700, "Parse error: empty body") };
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return { ok: false, response: rpcError(null, -32700, "Parse error") };
  }
  if (Array.isArray(parsed)) return { ok: false, response: rpcError(null, -32600, "Batch requests are not supported") };
  if (!parsed || typeof parsed !== "object") return { ok: false, response: rpcError(null, -32600, "Invalid Request") };
  return { ok: true, message: parsed as JsonRpcRequest };
}
