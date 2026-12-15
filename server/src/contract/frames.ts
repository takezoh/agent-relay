/**
 * Protocol v1 frames between the router and its devices (protocol/schema).
 *
 * This is the parser boundary on both ends that run in the Worker: the router
 * parses device frames, and the Remote MCP device parses router frames. Frames
 * arrive from a socket, so every field is checked here and nowhere else.
 */

import { isAgentId, parseCallSender, type CallSender } from "./agent.js";
import { parseToolList, TOOL_NAME_PATTERN, type ToolDefinition } from "./tools.js";

/** The revision this implementation speaks; protocol/version is its source. */
export const PROTOCOL_VERSION = 1 as const;

/** The handoff ops; they are the tool names in protocol/tools.json. */
export type HandoffOp = "allocate_handoff" | "get_handoff_status";

export function isHandoffOp(op: string): op is HandoffOp {
  return op === "allocate_handoff" || op === "get_handoff_status";
}

export const OPS = [
  "list_agents",
  "list_devices",
  "send_message",
  "list_messages",
  "get_message",
  "acknowledge",
  "mark_read",
  "mark_notified",
  "get_device_tools",
  "call_device_tool",
  "begin_transfer",
  "transfer_status",
  "list_attachments",
  "complete_transfer",
  "abort_transfer",
  "allocate_handoff",
  "get_handoff_status",
] as const;
export type Op = (typeof OPS)[number];

export function isOp(value: unknown): value is Op {
  return typeof value === "string" && (OPS as readonly string[]).includes(value);
}

/**
 * The ops a device may run as itself. It sends; it never reads its Agents' mail
 * or their read state, which belong to the Agents.
 */
export const DEVICE_OPS = [
  "list_agents",
  "list_devices",
  "send_message",
  "begin_transfer",
  "transfer_status",
  "complete_transfer",
  "abort_transfer",
] as const;

export function isDeviceOp(op: Op): boolean {
  return (DEVICE_OPS as readonly string[]).includes(op);
}

export interface AgentDecl {
  agent_id: string;
  name: string;
  description?: string;
  paused?: boolean;
}

export interface DeviceInfo {
  name?: string;
  platform?: string;
  version?: string;
}

export type DeviceFrame =
  | {
      type: "hello";
      protocol: number;
      /** Absent: the device claims no observation; the router keeps its list. */
      observed_at?: string;
      device: DeviceInfo;
      agents: AgentDecl[];
      /** Agents dropped because they did not parse. */
      skipped_agents: number;
      /** The device's tools; absent in a hello means none. */
      tools?: ToolDefinition[];
      /** Tools dropped by the checks (router/core/tools.ts). */
      skipped_tools?: number;
    }
  | { type: "agents_snapshot"; observed_at: string; agents: AgentDecl[]; skipped_agents: number }
  | { type: "tools_snapshot"; tools: ToolDefinition[]; skipped_tools: number }
  | { type: "tool_result"; call_id: string; ok: true; result: Record<string, unknown> }
  | { type: "tool_result"; call_id: string; ok: false; error: { code: string; message: string } }
  | { type: "agents_refresh_failed"; code: string; reason: string }
  | {
      type: "call";
      call_id: string;
      /** Who is calling: an Agent the device declared, or the device itself. */
      sender: CallSender;
      op: Op;
      args: Record<string, unknown>;
    }
  | { type: "ping" };

export interface CallError {
  missing_chunks?: number[];
  code: string;
  message: string;
  status: number;
}

export type RouterErrorCode =
  | "bad_frame"
  | "unknown_frame"
  | "protocol_mismatch"
  | "hello_required"
  | "router_error"
  | "unbound_socket";

export type RouterFrame =
  | { type: "welcome"; protocol: typeof PROTOCOL_VERSION; device_id: string; agents: number }
  | { type: "notify"; agent_id: string }
  | { type: "agents_refresh" }
  | { type: "call_result"; call_id: string; ok: true; result: Record<string, unknown> }
  | { type: "call_result"; call_id: string; ok: false; error: CallError }
  | {
      type: "tool_call";
      call_id: string;
      tool: string;
      arguments: Record<string, unknown>;
      /** The calling Agent's address, as the router verified it. */
      caller: string;
      /** Time left for the call; relative, so the device's clock does not matter. */
      timeout_ms: number;
      request_id?: string;
    }
  | { type: "pong" }
  | { type: "error"; code: RouterErrorCode; message: string };

export type ParseResult<T> = { ok: true; frame: T } | { ok: false; code: string; message: string };

const MAX_AGENTS = 500;
const MAX_REASON_LENGTH = 500;
const MAX_CODE_LENGTH = 100;
const MAX_NAME_LENGTH = 200;
const MAX_DESCRIPTION_LENGTH = 1000;
const CALL_ID_PATTERN = /^[A-Za-z0-9_-]{1,64}$/;
const MAX_TOOL_ERROR_MESSAGE_LENGTH = 1000;

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function fail<T>(code: string, message: string): ParseResult<T> {
  return { ok: false, code, message };
}

function objectOf(raw: unknown): Record<string, unknown> | null {
  if (typeof raw !== "string") return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return null;
  }
  return parsed && typeof parsed === "object" && !Array.isArray(parsed)
    ? (parsed as Record<string, unknown>)
    : null;
}

/** RFC 3339 as JavaScript parses it. */
export function isIsoTime(value: unknown): value is string {
  return typeof value === "string" && value !== "" && !Number.isNaN(Date.parse(value));
}

/**
 * Parse an Agent list. One bad row is skipped and counted, not fatal: one
 * malformed entry must not drop a device's whole list.
 */
export function parseAgents(raw: unknown): { agents: AgentDecl[]; skipped: number } {
  const agents: AgentDecl[] = [];
  let skipped = 0;
  const seen = new Set<string>();
  const candidates = Array.isArray(raw) ? raw.slice(0, MAX_AGENTS) : [];
  for (const candidate of candidates) {
    if (!candidate || typeof candidate !== "object") {
      skipped += 1;
      continue;
    }
    const agent = candidate as Record<string, unknown>;
    if (
      !isAgentId(agent.agent_id) ||
      typeof agent.name !== "string" ||
      agent.name === "" ||
      seen.has(agent.agent_id)
    ) {
      skipped += 1;
      continue;
    }
    seen.add(agent.agent_id);
    agents.push({
      agent_id: agent.agent_id,
      name: agent.name.slice(0, MAX_NAME_LENGTH),
      ...(typeof agent.description === "string" && agent.description !== ""
        ? { description: agent.description.slice(0, MAX_DESCRIPTION_LENGTH) }
        : {}),
      ...(typeof agent.paused === "boolean" ? { paused: agent.paused } : {}),
    });
  }
  return { agents, skipped };
}

/** Router side: a frame a device sent. */
export function parseDeviceFrame(raw: unknown): ParseResult<DeviceFrame> {
  const frame = objectOf(raw);
  if (!frame) return fail("bad_frame", "Frames must be a JSON object.");

  switch (frame.type) {
    case "hello": {
      if (typeof frame.protocol !== "number") {
        return fail("bad_frame", "hello.protocol must be a number.");
      }
      if (frame.observed_at !== undefined && !isIsoTime(frame.observed_at)) {
        return fail("bad_frame", "hello.observed_at must be an RFC 3339 time.");
      }
      const device: DeviceInfo = {};
      if (frame.device && typeof frame.device === "object") {
        const record = frame.device as Record<string, unknown>;
        if (typeof record.name === "string") device.name = record.name.slice(0, MAX_NAME_LENGTH);
        if (typeof record.platform === "string") device.platform = record.platform.slice(0, MAX_NAME_LENGTH);
        if (typeof record.version === "string") device.version = record.version.slice(0, MAX_NAME_LENGTH);
      }
      const { agents, skipped } = parseAgents(frame.agents);
      const declaredTools = parseToolList(frame.tools);
      return {
        ok: true,
        frame: {
          type: "hello",
          protocol: frame.protocol,
          ...(typeof frame.observed_at === "string" ? { observed_at: frame.observed_at } : {}),
          device,
          agents,
          skipped_agents: skipped,
          // Kept absent when the device sent none, so the frame encodes back unchanged.
          ...(frame.tools !== undefined ? { tools: declaredTools.tools, skipped_tools: declaredTools.skipped } : {}),
        },
      };
    }

    case "tools_snapshot": {
      if (!Array.isArray(frame.tools)) return fail("bad_frame", "tools_snapshot needs a tools array.");
      const { tools, skipped } = parseToolList(frame.tools);
      return { ok: true, frame: { type: "tools_snapshot", tools, skipped_tools: skipped } };
    }

    case "tool_result": {
      if (typeof frame.call_id !== "string" || !CALL_ID_PATTERN.test(frame.call_id)) {
        return fail("bad_frame", "tool_result.call_id must be the tool_call's call_id.");
      }
      if (frame.ok === true) {
        if (!isPlainObject(frame.result)) return fail("bad_frame", "tool_result.result must be an object.");
        return { ok: true, frame: { type: "tool_result", call_id: frame.call_id, ok: true, result: frame.result } };
      }
      if (frame.ok !== false || !isPlainObject(frame.error) || typeof frame.error.code !== "string" || frame.error.code === "") {
        return fail("bad_frame", "tool_result needs ok: true with a result, or ok: false with an error code.");
      }
      return {
        ok: true,
        frame: {
          type: "tool_result",
          call_id: frame.call_id,
          ok: false,
          error: {
            code: frame.error.code.slice(0, MAX_CODE_LENGTH),
            message:
              typeof frame.error.message === "string"
                ? frame.error.message.slice(0, MAX_TOOL_ERROR_MESSAGE_LENGTH)
                : "The device refused the call.",
          },
        },
      };
    }

    case "agents_snapshot": {
      if (!isIsoTime(frame.observed_at)) {
        return fail("bad_frame", "agents_snapshot needs observed_at (an RFC 3339 time).");
      }
      const { agents, skipped } = parseAgents(frame.agents);
      return {
        ok: true,
        frame: { type: "agents_snapshot", observed_at: frame.observed_at, agents, skipped_agents: skipped },
      };
    }

    case "agents_refresh_failed": {
      const code = typeof frame.code === "string" ? frame.code.trim().slice(0, MAX_CODE_LENGTH) : "";
      if (code === "") return fail("bad_frame", "agents_refresh_failed needs a code.");
      const reason =
        typeof frame.reason === "string" ? frame.reason.slice(0, MAX_REASON_LENGTH) : "agent list failed";
      return { ok: true, frame: { type: "agents_refresh_failed", code, reason } };
    }

    case "call": {
      if (typeof frame.call_id !== "string" || !CALL_ID_PATTERN.test(frame.call_id)) {
        return fail("bad_frame", "call.call_id must be 1-64 letters, digits, '_' or '-'.");
      }
      const sender = parseCallSender(frame.sender);
      if (!sender) {
        return fail(
          "bad_frame",
          'call.sender must be {"kind":"agent","agent_id":...} or {"kind":"device"}.',
        );
      }
      if (!isOp(frame.op)) {
        return fail("bad_frame", `call.op must be one of ${OPS.join(", ")}.`);
      }
      if (!frame.args || typeof frame.args !== "object" || Array.isArray(frame.args)) {
        return fail("bad_frame", "call.args must be an object.");
      }
      return {
        ok: true,
        frame: {
          type: "call",
          call_id: frame.call_id,
          sender,
          op: frame.op,
          args: frame.args as Record<string, unknown>,
        },
      };
    }

    case "ping":
      return { ok: true, frame: { type: "ping" } };

    default:
      return fail("unknown_frame", `Unknown frame type: ${String(frame.type)}.`);
  }
}

/** Device side (the Remote MCP device): a frame the router sent. */
export function parseRouterFrame(raw: unknown): ParseResult<RouterFrame> {
  const frame = objectOf(raw);
  if (!frame) return fail("bad_frame", "Frames must be a JSON object.");

  switch (frame.type) {
    case "welcome":
      if (frame.protocol !== PROTOCOL_VERSION || typeof frame.device_id !== "string") {
        return fail("bad_frame", `welcome needs protocol ${PROTOCOL_VERSION} and a device_id.`);
      }
      return {
        ok: true,
        frame: {
          type: "welcome",
          protocol: PROTOCOL_VERSION,
          device_id: frame.device_id,
          agents: typeof frame.agents === "number" ? frame.agents : 0,
        },
      };
    case "notify":
      if (!isAgentId(frame.agent_id)) return fail("bad_frame", "notify needs an agent_id.");
      return { ok: true, frame: { type: "notify", agent_id: frame.agent_id } };
    case "agents_refresh":
      return { ok: true, frame: { type: "agents_refresh" } };
    case "call_result": {
      if (typeof frame.call_id !== "string") return fail("bad_frame", "call_result needs a call_id.");
      if (frame.ok === true) {
        const result =
          frame.result && typeof frame.result === "object" && !Array.isArray(frame.result)
            ? (frame.result as Record<string, unknown>)
            : {};
        return { ok: true, frame: { type: "call_result", call_id: frame.call_id, ok: true, result } };
      }
      const error = (frame.error ?? {}) as Record<string, unknown>;
      return {
        ok: true,
        frame: {
          type: "call_result",
          call_id: frame.call_id,
          ok: false,
          error: {
            code: typeof error.code === "string" ? error.code : "router_error",
            message: typeof error.message === "string" ? error.message : "The router refused the call.",
            ...(Array.isArray(error.missing_chunks) && error.missing_chunks.every(Number.isInteger) ? { missing_chunks: error.missing_chunks as number[] } : {}),
            status: typeof error.status === "number" ? error.status : 500,
          },
        },
      };
    }
    case "tool_call": {
      if (typeof frame.call_id !== "string" || !CALL_ID_PATTERN.test(frame.call_id)) {
        return fail("bad_frame", "tool_call needs a call_id.");
      }
      if (typeof frame.tool !== "string" || !TOOL_NAME_PATTERN.test(frame.tool)) {
        return fail("bad_frame", "tool_call needs a tool name.");
      }
      if (!isPlainObject(frame.arguments) || typeof frame.caller !== "string") {
        return fail("bad_frame", "tool_call needs arguments and a caller.");
      }
      if (typeof frame.timeout_ms !== "number" || !(frame.timeout_ms > 0)) {
        return fail("bad_frame", "tool_call needs a positive timeout_ms.");
      }
      return {
        ok: true,
        frame: {
          type: "tool_call",
          call_id: frame.call_id,
          tool: frame.tool,
          arguments: frame.arguments,
          caller: frame.caller,
          timeout_ms: frame.timeout_ms,
          ...(typeof frame.request_id === "string" ? { request_id: frame.request_id } : {}),
        },
      };
    }
    case "pong":
      return { ok: true, frame: { type: "pong" } };
    case "error":
      return {
        ok: true,
        frame: {
          type: "error",
          code: (typeof frame.code === "string" ? frame.code : "router_error") as RouterErrorCode,
          message: typeof frame.message === "string" ? frame.message : "",
        },
      };
    default:
      return fail("unknown_frame", `Unknown frame type: ${String(frame.type)}.`);
  }
}

/** Encode a frame for the wire. The parse-only `skipped_*` counts are dropped. */
export function encodeFrame(frame: RouterFrame | DeviceFrame): string {
  if (frame.type === "hello") {
    const { skipped_agents: _agents, skipped_tools: _tools, ...rest } = frame;
    return JSON.stringify(rest);
  }
  if (frame.type === "agents_snapshot") {
    const { skipped_agents: _skipped, ...rest } = frame;
    return JSON.stringify(rest);
  }
  if (frame.type === "tools_snapshot") {
    const { skipped_tools: _skipped, ...rest } = frame;
    return JSON.stringify(rest);
  }
  return JSON.stringify(frame);
}
