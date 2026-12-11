/**
 * The Device interface (Agents on Device): what a host needs to know about a
 * device implementation.
 *
 * A device is an implementation, not a transport. The MCP mount exposes a
 * device at `/<device>/mcp`; the daemon runs the `orca` device over its router
 * socket. The host never branches on a device name: it asks the descriptor.
 */

import type { AgentDecl } from "./frames.js";
import type { ToolDefinition } from "./tools.js";

/** A device's static identity and the Agent it declares. */
export interface DeviceDescriptor {
  readonly kind: "muse" | "duet" | "dots";
  /** Wire device name. Some devices derive it from their owner. */
  name(owner: string): string;
  /** The Agent id this device exposes. */
  readonly agentId: string;
  /** The device info sent in `hello` / `welcome`. */
  info(): { name: string; platform: string; version: string };
}

/** What a device may declare; kept here so both languages share the shape. */
export interface DeviceDeclaration {
  readonly agents: AgentDecl[];
  readonly tools: readonly ToolDefinition[];
}
