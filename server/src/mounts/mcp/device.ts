/**
 * What a device mounted on the MCP transport may do.
 *
 * The host owns the transport, the Agent registry and the router link. A device
 * owns its own behaviour: reply scope, events, notification handling and the
 * stored-message hook. The host never branches on a device name.
 */

import type { JsonRpcId, JsonRpcResponse, ToolDefinition, ToolResult } from "../../adapters/mcp/jsonrpc.js";
import type { DeviceDescriptor } from "../../contract/device.js";
import type { RelaySettings } from "../../shared/settings.js";

export interface DeviceContext {
  readonly env: RelayEnv;
  readonly sql: SqlStorage;
  settings(): RelaySettings;
  /** One agent call to the router (the host's call correlation). */
  call(agentId: string, tool: string, args: Record<string, unknown>): Promise<ToolResult>;
  /** Re-arm the object's alarm at now. */
  wake(): Promise<void>;
  /** Record one Agent call in the host registry, without a router call. */
  touch(agentId: string, now: string): void;
  ensureLink(): Promise<unknown>;
  waitUntil(promise: Promise<unknown>): void;
}

export interface DeviceRuntime {
  readonly descriptor: DeviceDescriptor;
  /** Extra MCP tools this device adds (beyond tools.json and handoff). */
  tools(subject: string | undefined): readonly ToolDefinition[];
  /** Return a result to intercept the call before it reaches the router. */
  beforeCall(agentId: string, tool: string, args: Record<string, unknown>): Promise<ToolResult | undefined>;
  afterCall(agentId: string, tool: string, args: Record<string, unknown>, result: ToolResult): void;
  readonly events?: (method: string, params: Record<string, unknown>, id: JsonRpcId) => Promise<JsonRpcResponse>;
  /** A router notify hint for one of this device's Agents. */
  onNotify?(agentId: string): void;
  /** The router forwarded a stored message for this device. */
  onStored?(id: string, createdAt: string, number: string): Promise<Response>;
  /** The router asks for a get_message augmentation. */
  onGetMessage?(id: string): Promise<Response>;
  /** Called after each MCP request, e.g. to arm a periodic scan. */
  onRequest?(): Promise<void>;
  /** Called at the start of each alarm (wake the Agent, scan). */
  onAlarm?(now: string): Promise<void>;
  /** Called at the end of each alarm. */
  drain?(retentionSeconds: number): Promise<void>;
  /** The next time this device needs an alarm, or null. */
  nextAlarm?(): number | null;
}
