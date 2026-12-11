/**
 * Device tools, pure rules: what the router checks in a declared tool list, in
 * `call_device_tool` arguments, and in what a device answers to `tool_call`.
 *
 * A device defines its tools freely. The router checks a name, an object
 * inputSchema and sizes, and keeps every other field as the device wrote it. One
 * optional field it does read: `requiresHuman` (the caller must have come
 * through the owner sign-in). It never checks arguments against a schema; the
 * device does (`invalid_arguments`).
 */

import { isDeviceId } from "./agent.js";
import { failure, utf8Length, type Failure } from "../router/domain/messaging.js";
import type { CallError } from "./frames.js";

export const TOOL_NAME_PATTERN = /^[A-Za-z0-9_.-]{1,128}$/;
/** One tool definition, as JSON. */
export const MAX_TOOL_BYTES = 32 * 1024;
export const MAX_TOOLS = 100;
/** The whole kept list, as JSON. */
export const MAX_TOOL_LIST_BYTES = 256 * 1024;

export const DEFAULT_TOOL_TIMEOUT_SECONDS = 30;
export const MAX_TOOL_TIMEOUT_SECONDS = 120;
/** How much longer the calling device waits than the router, so the router's answer always arrives first. */
export const CALLER_MARGIN_SECONDS = 5;
export const MAX_TOOL_ARGUMENTS_BYTES = 64 * 1024;
export const MAX_TOOL_RESULT_BYTES = 256 * 1024;
/** Calls waiting on one target device at a time. */
export const MAX_TOOL_CALLS_PER_DEVICE = 16;
export const MAX_REQUEST_ID_LENGTH = 128;

/** A tool definition as the device declared it: a name, an inputSchema, and anything else. */
export type ToolDefinition = Record<string, unknown> & { name: string; inputSchema: Record<string, unknown> };

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function jsonBytes(value: unknown): number {
  return utf8Length(JSON.stringify(value));
}

/**
 * Check a declared tool list. A bad entry is dropped and counted, never the whole
 * list (as with Agents). A name declared twice drops every entry with that name,
 * so the router never picks one copy silently. The kept list is a prefix of the
 * valid entries: at most MAX_TOOLS, and at most MAX_TOOL_LIST_BYTES in total, so
 * a device controls what is kept by its order.
 */
export function parseToolList(raw: unknown): { tools: ToolDefinition[]; skipped: number } {
  if (!Array.isArray(raw)) return { tools: [], skipped: 0 };
  let skipped = 0;
  const valid: ToolDefinition[] = [];
  for (const entry of raw) {
    if (
      !isObject(entry) ||
      typeof entry.name !== "string" ||
      !TOOL_NAME_PATTERN.test(entry.name) ||
      !isObject(entry.inputSchema) ||
      jsonBytes(entry) > MAX_TOOL_BYTES
    ) {
      skipped += 1;
      continue;
    }
    valid.push(entry as ToolDefinition);
  }

  const counts = new Map<string, number>();
  for (const entry of valid) counts.set(entry.name, (counts.get(entry.name) ?? 0) + 1);
  const unique = valid.filter((entry) => counts.get(entry.name) === 1);
  skipped += valid.length - unique.length;

  const tools: ToolDefinition[] = [];
  let bytes = 0;
  for (const entry of unique) {
    const size = jsonBytes(entry);
    if (tools.length >= MAX_TOOLS || bytes + size > MAX_TOOL_LIST_BYTES) break;
    tools.push(entry);
    bytes += size;
  }
  skipped += unique.length - tools.length;
  return { tools, skipped };
}

export function findTool(tools: readonly ToolDefinition[], name: string): ToolDefinition | null {
  return tools.find((entry) => entry.name === name) ?? null;
}

export interface CallInput {
  device: string;
  tool: string;
  arguments: Record<string, unknown>;
  timeoutSeconds: number;
  requestId?: string;
}

/** Validate `call_device_tool` arguments. The caller is not an argument: it is the calling Agent. */
export function validateCallInput(args: Record<string, unknown>): { ok: true; value: CallInput } | Failure {
  if (!isDeviceId(args.device)) {
    return failure("invalid_device", "device must be a device_id, as list_agents returns it.", 400);
  }
  if (typeof args.tool !== "string" || !TOOL_NAME_PATTERN.test(args.tool)) {
    return failure("invalid_tool", "tool must be a tool name, as get_device_tools returns it.", 400);
  }
  const toolArgs = args.arguments ?? {};
  if (!isObject(toolArgs)) {
    return failure("invalid_arguments", "arguments must be an object.", 400);
  }
  if (jsonBytes(toolArgs) > MAX_TOOL_ARGUMENTS_BYTES) {
    return failure("arguments_too_large", `arguments must be at most ${MAX_TOOL_ARGUMENTS_BYTES} bytes as JSON.`, 413);
  }
  const timeout = args.timeout_seconds ?? DEFAULT_TOOL_TIMEOUT_SECONDS;
  if (typeof timeout !== "number" || !Number.isInteger(timeout) || timeout < 1 || timeout > MAX_TOOL_TIMEOUT_SECONDS) {
    return failure("invalid_timeout", `timeout_seconds must be an integer from 1 to ${MAX_TOOL_TIMEOUT_SECONDS}.`, 400);
  }
  const requestId = args.request_id;
  if (
    requestId !== undefined &&
    (typeof requestId !== "string" || requestId.length === 0 || requestId.length > MAX_REQUEST_ID_LENGTH)
  ) {
    return failure("invalid_request_id", `request_id must be 1-${MAX_REQUEST_ID_LENGTH} characters.`, 400);
  }
  return {
    ok: true,
    value: {
      device: args.device,
      tool: args.tool,
      arguments: toolArgs,
      timeoutSeconds: timeout,
      ...(requestId !== undefined ? { requestId } : {}),
    },
  };
}

/**
 * How long a calling device waits for the router's answer to one agent_call.
 * For call_device_tool that is the call's own timeout plus a margin, so the
 * router's tool_timeout always arrives before the device gives up; every other
 * op keeps the device's usual wait.
 */
export function callerWaitSeconds(op: string, args: Record<string, unknown>, usualSeconds: number): number {
  if (op === "transfer_status" && typeof args.wait_seconds === "number") return Math.max(usualSeconds, Math.min(20,args.wait_seconds)+CALLER_MARGIN_SECONDS);
  if (op !== "call_device_tool") return usualSeconds;
  const timeout = args.timeout_seconds;
  const seconds =
    typeof timeout === "number" && Number.isInteger(timeout) && timeout >= 1 && timeout <= MAX_TOOL_TIMEOUT_SECONDS
      ? timeout
      : DEFAULT_TOOL_TIMEOUT_SECONDS;
  return seconds + CALLER_MARGIN_SECONDS;
}

/** The codes a device may answer with; anything else reaches the caller as tool_failed. */
const DEVICE_ERROR_STATUS: Readonly<Record<string, number>> = {
  unknown_tool: 404,
  invalid_arguments: 400,
  forbidden: 403,
  busy: 503,
};

export function deviceFailure(error: { code: string; message: string }): CallError {
  const status = DEVICE_ERROR_STATUS[error.code];
  if (status !== undefined) return { code: error.code, message: error.message, status };
  return { code: "tool_failed", message: `The device failed the call (${error.code}): ${error.message}`, status: 502 };
}

export function resultTooLarge(result: Record<string, unknown>): boolean {
  return jsonBytes(result) > MAX_TOOL_RESULT_BYTES;
}
