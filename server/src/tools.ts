/**
 * Remote MCP tool contract.
 *
 * Tools: list_devices, list_bots, send_message, list_messages, get_message,
 * get_message_status. The shapes are documented in README.md.
 *
 * `send_message` persists the row BEFORE it answers. The row is written once,
 * already in `queued` (the `accepted` state is the meaning of the answer, not a
 * second write): a crash between "insert accepted" and "enqueue" would leave a
 * message that nothing ever dispatches.
 */

import type { Principal } from "./core/authorization.js";
import { resolveBotRecipient, resolveDeviceScope } from "./core/authorization.js";
import {
  snapshotStaleness,
  type RefreshOutcome,
  type StaleReason,
} from "./core/discovery.js";
import {
  validateSendMessage,
  decideIdempotency,
  isMessageId,
} from "./core/idempotency.js";
import {
  createMessageRecord,
  enqueue,
  expiresAt,
  publicMessage,
  DEFAULT_TTL_SECONDS,
  type MessageRecord,
} from "./core/messages.js";
import { isTerminal } from "./core/state.js";
import { clampLimit } from "./limits.js";
import type { DeviceRecord, RelayStore } from "./store.js";

export interface ToolContext {
  store: RelayStore;
  principal: Principal;
  /** ISO timestamp for this request. */
  now: string;
  ttlSeconds?: number;
  /** How old a bot snapshot may be before it is reported stale. */
  botsStaleSeconds: number;
  isDeviceConnected(deviceId: string): boolean;
  /** Fire-and-forget dispatch; must not delay the answer. */
  wakeDevice(deviceId: string): void;
  /**
   * Ask one connected device for a fresh bot list and wait a bounded time for
   * the answer. The router still stores a late answer; this only decides what
   * this call reports.
   */
  refreshBots(deviceId: string): Promise<RefreshOutcome>;
}

export interface ToolResult {
  isError: boolean;
  structured: Record<string, unknown>;
  text: string;
}

export interface ToolDefinition {
  name: string;
  title: string;
  description: string;
  inputSchema: Record<string, unknown>;
}

export const TOOL_DEFINITIONS: readonly ToolDefinition[] = [
  {
    name: "list_devices",
    title: "List devices",
    description:
      "Devices (computers running the Orca daemon) visible to the authenticated caller, with when each was last seen. connected is the socket state now; observed_at is when the daemon last read its bot list. stale means that list may be outdated: the device is offline, the snapshot is older than the TTL, or the last re-read failed. connected and stale are independent (a long-connected device can be stale).",
    inputSchema: { type: "object", properties: {}, additionalProperties: false },
  },
  {
    name: "list_bots",
    title: "List bots on a device",
    description:
      "Orca bots discovered on a device, from the daemon snapshot of `orca bot list --json`. bot_id is the stable Orca UUID and the only routing key; the name is informational. paused means the bot is not currently running: a paused bot is still started and delivered to, so it does not make the bot unreachable. Every entry carries observed_at (when the daemon read the list) and stale (the snapshot may be outdated: offline device, older than the TTL, or the last re-read failed), so an offline device is never reported as fresh. With refresh: true the connected devices are asked to re-read their list, and the answer waits a bounded time before falling back to stale: true.",
    inputSchema: {
      type: "object",
      properties: {
        device_id: {
          type: "string",
          description: "Device id from list_devices. Omit for every visible device.",
        },
        refresh: {
          type: "boolean",
          description: "Ask connected devices to re-read `orca bot list --json` before answering.",
        },
      },
      additionalProperties: false,
    },
  },
  {
    name: "send_message",
    title: "Send a message to an Orca bot",
    description:
      "Queue a message for an Orca bot. Returns as soon as the message is stored (state queued); delivery and the bot answer are separate steps. Pass idempotency_key to make retries safe.",
    inputSchema: {
      type: "object",
      properties: {
        bot_id: { type: "string", description: "Orca bot UUID from list_bots." },
        bot_name: { type: "string", description: "Bot name at send time (informational)." },
        subject: { type: "string" },
        body: { type: "string" },
        reply_to: { type: "string", description: "Message id this answers (msg_...)." },
        idempotency_key: { type: "string" },
      },
      required: ["bot_id", "body"],
      additionalProperties: false,
    },
  },
  {
    name: "list_messages",
    title: "List messages",
    description:
      "Messages this device sent, oldest first, optionally narrowed by bot or by the message they answer.",
    inputSchema: {
      type: "object",
      properties: {
        bot_id: { type: "string" },
        reply_to: { type: "string" },
        limit: { type: "number" },
      },
      additionalProperties: false,
    },
  },
  {
    name: "get_message",
    title: "Get one message",
    description: "One message with its state, attempts, Orca message id and reply, if any.",
    inputSchema: {
      type: "object",
      properties: { message_id: { type: "string" } },
      required: ["message_id"],
      additionalProperties: false,
    },
  },
  {
    name: "get_message_status",
    title: "Get message status",
    description:
      "Just the lifecycle of one message: accepted -> queued -> dispatching -> delivered -> reply_received, or failed / expired, plus which acknowledgement stage it reached.",
    inputSchema: {
      type: "object",
      properties: { message_id: { type: "string" } },
      required: ["message_id"],
      additionalProperties: false,
    },
  },
];

export const TOOL_NAMES: readonly string[] = TOOL_DEFINITIONS.map((tool) => tool.name);

export async function callTool(
  name: string,
  args: Record<string, unknown>,
  ctx: ToolContext,
): Promise<ToolResult> {
  switch (name) {
    case "list_devices":
      return listDevices(ctx);
    case "list_bots":
      return listBots(args, ctx);
    case "send_message":
      return sendMessage(args, ctx);
    case "list_messages":
      return listMessages(args, ctx);
    case "get_message":
      return getMessage(args, ctx);
    case "get_message_status":
      return getMessageStatus(args, ctx);
    default:
      return error("unknown_tool", `No tool named ${name}.`);
  }
}

function listDevices(ctx: ToolContext): ToolResult {
  const device = ctx.store.getDevice(ctx.principal.deviceId);
  const devices = device ? [deviceView(device, ctx)] : [];
  return ok({ devices });
}

async function listBots(args: Record<string, unknown>, ctx: ToolContext): Promise<ToolResult> {
  const scope = resolveDeviceScope(ctx.principal, args.device_id);
  if (!scope.ok) return error(scope.code, scope.message, scope.status);
  const requested =
    typeof args.device_id === "string" && args.device_id !== "" ? args.device_id : null;

  // One re-read per connected device, all at once, each bounded by the same
  // wait. A failure here is not fatal: the snapshot is returned with stale.
  const failures = new Map<string, RefreshOutcome>();
  if (args.refresh === true) {
    await Promise.all(
      scope.deviceIds.map(async (deviceId) => {
        if (!ctx.isDeviceConnected(deviceId)) return;
        failures.set(deviceId, await ctx.refreshBots(deviceId));
      }),
    );
  }

  const bots: Record<string, unknown>[] = [];
  const devices: Record<string, unknown>[] = [];
  for (const deviceId of scope.deviceIds) {
    const device = ctx.store.getDevice(deviceId);
    if (!device) continue;
    const connected = ctx.isDeviceConnected(deviceId);
    // Without device_id, only devices that are connected or still hold a
    // snapshot are listed: a device we know nothing about is not an inventory.
    if (requested === null && !connected && device.bots_observed_at === undefined) continue;
    const view = deviceView(device, ctx, failures.get(deviceId));
    devices.push(view);
    for (const bot of ctx.store.listBots(deviceId)) {
      bots.push({
        device_id: deviceId,
        bot_id: bot.bot_id,
        name: bot.name,
        specialty: bot.specialty ?? null,
        paused: bot.paused ?? false,
        // The snapshot's time, not the bot's: one snapshot dates every entry.
        observed_at: view.observed_at,
        stale: view.stale,
      });
    }
  }

  return ok({ device_id: requested, bots, devices });
}

/**
 * One device as both tools report it. list_bots.devices[] and list_devices
 * share this shape so `connected` and `stale` cannot drift apart.
 */
function deviceView(
  device: DeviceRecord,
  ctx: ToolContext,
  failure?: RefreshOutcome,
): {
  device_id: string;
  name: string | null;
  platform: string | null;
  connected: boolean;
  connected_at: string;
  last_seen: string;
  observed_at: string | null;
  stale: boolean;
  stale_reasons: StaleReason[];
  last_refresh_error: string | null;
} {
  const observedAt = device.bots_observed_at ?? null;
  const lastRefreshError = failure
    ? describeRefreshFailure(failure)
    : (device.bots_refresh_error ?? null);
  const staleness = snapshotStaleness({
    observedAt,
    connected: ctx.isDeviceConnected(device.device_id),
    now: ctx.now,
    staleSeconds: ctx.botsStaleSeconds,
    lastRefreshError,
  });
  return {
    device_id: device.device_id,
    name: device.name ?? null,
    platform: device.platform ?? null,
    connected: ctx.isDeviceConnected(device.device_id),
    connected_at: device.connected_at,
    last_seen: device.last_seen,
    observed_at: observedAt,
    stale: staleness.stale,
    stale_reasons: staleness.reasons,
    last_refresh_error: lastRefreshError,
  };
}

function describeRefreshFailure(failure: RefreshOutcome): string | null {
  if (failure.ok) return null;
  const code = failure.code ? failure.code : "refresh_failed";
  return failure.reason ? `${code}: ${failure.reason}` : code;
}

function sendMessage(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const validation = validateSendMessage(args);
  if (!validation.ok) return error(validation.code, validation.message, validation.status);
  const input = validation.value;
  const deviceId = ctx.principal.deviceId;

  if (input.idempotency_key) {
    const existing = ctx.store.findByIdempotencyKey(deviceId, input.idempotency_key);
    const decision = decideIdempotency(existing, { ...input, device_id: deviceId });
    if (decision.action === "replay" && existing) {
      return ok({ message: publicMessage(existing), accepted: true, idempotent_replay: true });
    }
    if (decision.action === "conflict") {
      return error(
        "idempotency_conflict",
        "This idempotency_key was already used with different content.",
        409,
      );
    }
  }

  const resolved = resolveBotRecipient({
    principal: ctx.principal,
    bots: ctx.store.listBots(deviceId),
    botId: input.bot_id,
  });
  if (!resolved.ok) return error(resolved.code, resolved.message, resolved.status);

  const record = enqueue(
    createMessageRecord({
      id: newMessageId(),
      deviceId,
      input: { ...input, bot_name: input.bot_name ?? resolved.bot.name },
      now: ctx.now,
    }),
    ctx.now,
  );

  // 1) durable row, before anything is answered. Nothing below may run if this
  //    throws: the caller must not believe a message was accepted.
  try {
    const outcome = ctx.store.insertMessage(record);
    if (outcome === "duplicate") {
      // We lost a race with a concurrent identical send: answer like a replay.
      const existing = input.idempotency_key
        ? ctx.store.findByIdempotencyKey(deviceId, input.idempotency_key)
        : null;
      if (existing) {
        const decision = decideIdempotency(existing, { ...input, device_id: deviceId });
        if (decision.action === "conflict") {
          return error(
            "idempotency_conflict",
            "This idempotency_key was already used with different content.",
            409,
          );
        }
        return ok({
          message: publicMessage(existing),
          accepted: true,
          idempotent_replay: true,
        });
      }
      return error("storage_conflict", "A message with this id already exists.", 409);
    }
  } catch (cause) {
    return error(
      "storage_error",
      `The message was not stored, so nothing was accepted. ${
        cause instanceof Error ? cause.message : ""
      }`.trim(),
      503,
    );
  }

  // 2) wake the device after the row exists; delivery must not delay the answer.
  ctx.wakeDevice(deviceId);

  return ok({ message: publicMessage(record), accepted: true, idempotent_replay: false }, 202);
}

function listMessages(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const rows = ctx.store.listMessages({
    deviceId: ctx.principal.deviceId,
    ...(typeof args.bot_id === "string" ? { botId: args.bot_id } : {}),
    ...(typeof args.reply_to === "string" ? { replyTo: args.reply_to } : {}),
    limit: clampLimit(typeof args.limit === "number" ? args.limit : undefined),
  });
  return ok({ messages: rows.map(publicMessage) });
}

function getMessage(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const found = loadOwnMessage(args, ctx);
  if (!found.ok) return found.result;
  return ok({ message: publicMessage(found.record) });
}

function getMessageStatus(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const found = loadOwnMessage(args, ctx);
  if (!found.ok) return found.result;
  const record = found.record;
  return ok({
    message_id: record.id,
    state: record.state,
    terminal: isTerminal(record.state),
    attempts: record.attempts,
    orca_message_id: record.orca_message_id ?? null,
    has_reply: Boolean(record.reply),
    last_error: record.last_error ?? null,
    acks: {
      router_at: record.acks.router_at,
      daemon_at: record.acks.daemon_at ?? null,
      orca_at: record.acks.orca_at ?? null,
    },
    updated_at: record.updated_at,
    expires_at: expiresAt(record, ctx.ttlSeconds ?? DEFAULT_TTL_SECONDS),
  });
}

function loadOwnMessage(
  args: Record<string, unknown>,
  ctx: ToolContext,
): { ok: true; record: MessageRecord } | { ok: false; result: ToolResult } {
  const messageId = typeof args.message_id === "string" ? args.message_id : "";
  if (!isMessageId(messageId)) {
    return { ok: false, result: error("invalid_message_id", "message_id must look like msg_...", 400) };
  }
  const record = ctx.store.getMessage(ctx.principal.deviceId, messageId);
  // A device sees only its own messages; the id must not be an oracle.
  if (!record) {
    return {
      ok: false,
      result: error("message_not_found", "No such message for this device.", 404),
    };
  }
  return { ok: true, record };
}

function ok(structured: Record<string, unknown>, status = 200): ToolResult {
  return {
    isError: false,
    structured: { ...structured, status },
    text: JSON.stringify(structured),
  };
}

function error(code: string, message: string, status = 400): ToolResult {
  const structured = { error: { code, message, status } };
  return { isError: true, structured, text: JSON.stringify(structured) };
}

/** `msg_` + 12 hex chars, the same shape Orca prints for its own messages. */
export function newMessageId(): string {
  const bytes = new Uint8Array(6);
  crypto.getRandomValues(bytes);
  const hex = [...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("");
  return `msg_${hex}`;
}
