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
import { requireDeviceScope, resolveBotRecipient } from "./core/authorization.js";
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
import type { RelayStore } from "./store.js";

export interface ToolContext {
  store: RelayStore;
  principal: Principal;
  /** ISO timestamp for this request. */
  now: string;
  ttlSeconds?: number;
  isDeviceConnected(deviceId: string): boolean;
  /** Fire-and-forget dispatch; must not delay the answer. */
  wakeDevice(deviceId: string): void;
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
      "Devices (computers running the Orca daemon) visible to the authenticated caller, with when each was last seen. connected is the socket state now; observed_at is when the daemon last read its bot list.",
    inputSchema: { type: "object", properties: {}, additionalProperties: false },
  },
  {
    name: "list_bots",
    title: "List bots on a device",
    description:
      "Orca bots discovered on a device, from the daemon snapshot of `orca bot list --json`. bot_id is the stable Orca UUID and the only routing key; the name is informational. paused means the bot is not currently running: a paused bot is still started and delivered to, so it does not make the bot unreachable. observed_at is when the daemon read the list.",
    inputSchema: {
      type: "object",
      properties: {
        device_id: { type: "string", description: "Device id from list_devices." },
      },
      required: ["device_id"],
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
  const devices = device
    ? [
        {
          device_id: device.device_id,
          name: device.name ?? null,
          platform: device.platform ?? null,
          connected_at: device.connected_at,
          last_seen: device.last_seen,
          connected: ctx.isDeviceConnected(device.device_id),
          observed_at: device.bots_observed_at ?? null,
        },
      ]
    : [];
  return ok({ devices });
}

function listBots(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const scope = requireDeviceScope(ctx.principal, args.device_id);
  if (!scope.ok) return error(scope.code, scope.message, scope.status);
  const device = ctx.store.getDevice(scope.deviceId);
  const observedAt = device?.bots_observed_at ?? null;
  const bots = ctx.store.listBots(scope.deviceId);
  return ok({
    device_id: scope.deviceId,
    observed_at: observedAt,
    bots: bots.map((bot) => ({
      bot_id: bot.bot_id,
      name: bot.name,
      specialty: bot.specialty ?? null,
      paused: bot.paused ?? false,
      observed_at: observedAt,
    })),
  });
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
