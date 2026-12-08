/**
 * Remote MCP tool contract.
 *
 * Tools: list_devices, list_bots, send_message, list_messages, get_message,
 * get_message_status, acknowledge. The shapes are documented in README.md.
 *
 * `list_messages` is the Remote Inbox by default (bot -> Remote): the answers
 * are messages of their own, not a field on the request. `direction: "sent"`
 * still lists the requests this device made, so changing the default does not
 * hide what used to be the only view.
 *
 * `send_message` persists the row BEFORE it answers. The row is written once,
 * already in `queued` (the `accepted` state is the meaning of the answer, not a
 * second write): a crash between "insert accepted" and "enqueue" would leave a
 * message that nothing ever dispatches.
 */

import type { Principal } from "./core/authorization.js";
import {
  resolveBotRecipient,
  resolveDeviceScope,
  resolveSendTarget,
} from "./core/authorization.js";
import { isDeviceLive } from "./core/presence.js";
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
  decodeCursor,
  enqueue,
  expiresAt,
  listMessage,
  newMessageId,
  publicMessage,
  DEFAULT_TTL_SECONDS,
  type MessageCursor,
  type MessageDirection,
  type MessageRecord,
} from "./core/messages.js";
import { isTerminal } from "./core/state.js";
import { clampLimit } from "./limits.js";
import type { DeviceRecord, RelayStore } from "./store.js";

export interface ToolContext {
  store: RelayStore;
  principal: Principal;
  /**
   * A `RELAY_MCP_ADMINS` principal: it may address every device over `/mcp`.
   * The Worker decides this from the verified identity and passes it down; the
   * `/ws/device` path never sets it.
   */
  admin: boolean;
  /** A verified Access principal granted global list_devices visibility only. */
  listAllDevices: boolean;
  /** ISO timestamp for this request. */
  now: string;
  ttlSeconds?: number;
  /** How old a bot snapshot may be before it is reported stale. */
  botsStaleSeconds: number;
  /** How long an offline device keeps its row (core/presence.ts). */
  deviceGraceSeconds: number;
  isDeviceConnected(deviceId: string): boolean;
  /** Fire-and-forget dispatch; must not delay the answer. */
  wakeDevice(deviceId: string): void;
  /**
   * Ask one connected device for a fresh bot list and wait a bounded time for
   * the answer. The answer replaces the stored snapshot (a late answer too);
   * this only decides what the calling tool reports.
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
      "Devices (computers running the Orca daemon) visible to the authenticated caller, with when each was last seen. A device is listed while it is connected or was offline for less than the grace period (10 minutes by default); after that it is removed and must connect again to reappear. A connected device is asked to re-read its bot list first, so this call may wait a bounded time. connected is the socket state now; observed_at is when the daemon last read its bot list. stale means that list may be outdated: the device is offline, the snapshot is older than the TTL, or the last re-read failed. connected and stale are independent (a long-connected device can be stale).",
    inputSchema: { type: "object", properties: {}, additionalProperties: false },
  },
  {
    name: "list_bots",
    title: "List bots on a device",
    description:
      "Orca bots discovered on a device, from the daemon snapshot of `orca bot list --json`. bot_id is the stable Orca UUID and the only routing key; the name is informational. paused means the bot is not currently running: a paused bot is still started and delivered to, so it does not make the bot unreachable. Every entry carries observed_at (when the daemon read the list) and stale (the snapshot may be outdated: offline device, older than the TTL, or the last re-read failed), so an offline device is never reported as fresh. A connected device is always asked to re-read its list first, and the answer replaces the stored list; if the re-read does not arrive in time the stored list is returned with stale: true. Offline devices keep their last list, marked stale, until their grace period ends. refresh is accepted for compatibility and no longer changes the result.",
    inputSchema: {
      type: "object",
      properties: {
        device_id: {
          type: "string",
          description: "Device id from list_devices. Omit for every visible device.",
        },
        refresh: {
          type: "boolean",
          description: "Deprecated: connected devices are always re-read. Accepted and ignored.",
        },
      },
      additionalProperties: false,
    },
  },
  {
    name: "send_message",
    title: "Send a message to an Orca bot",
    description:
      "Queue a message for an Orca bot. Returns as soon as the message is stored (state queued); delivery and the bot answer are separate steps. A connected device's bot list is re-read first, so a bot Orca no longer has is refused with unknown_bot; a device past its grace period is refused with device_not_live. Pass idempotency_key to make retries safe.",
    inputSchema: {
      type: "object",
      properties: {
        bot_id: { type: "string", description: "Orca bot UUID from list_bots." },
        device_id: {
          type: "string",
          description:
            "Which device's bot to send to. Defaults to this principal's own device. Only a RELAY_MCP_ADMINS principal may name another device, and it must do so when more than one device is registered (otherwise the call fails with ambiguous_device).",
        },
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
    title: "List the Remote Inbox",
    description:
      "The inbox: answers a bot sent to this device, oldest first. Administrators can read across devices. Pass a request ID as conversation to find its replies. Each answer is its own message with reply_to (the request it answers), kind (reply / progress / error) and read (already acknowledged). direction: \"sent\" lists the requests this device made instead, with every reply of one request kept as a separate message, so several answers to one request are all returned. Acknowledge what you have processed; unread_only then shows what is left. next_cursor pages: pass it as cursor to continue, and null means the end. A cursor is opaque: do not parse or build one.",
    inputSchema: {
      type: "object",
      properties: {
        direction: {
          type: "string",
          enum: ["received", "sent"],
          description: "received (default) is the inbox; sent is the requests this device made.",
        },
        unread_only: {
          type: "boolean",
          description: "Only messages not acknowledged yet (received only).",
        },
        conversation: {
          type: "string",
          description:
            "A message id: the thread it belongs to (the request and every answer to it).",
        },
        cursor: { type: "string", description: "next_cursor from the previous page." },
        bot_id: {
          type: "string",
          description: "With direction: sent, only requests to this bot.",
        },
        limit: { type: "number" },
      },
      additionalProperties: false,
    },
  },
  {
    name: "get_message",
    title: "Get one message",
    description:
      "Look up a request or reply by message_id. Administrators can look up messages across devices. A request has a delivery state, attempts, and acknowledgements. A reply has reply_to, kind, and read.",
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
      "The delivery lifecycle of one request: accepted -> queued -> dispatching -> delivered -> reply_received, or unknown / failed / expired, plus which acknowledgement stage it reached and whether any answer arrived. Use the request's message_id. Administrators can look up requests across devices.",
    inputSchema: {
      type: "object",
      properties: { message_id: { type: "string" } },
      required: ["message_id"],
      additionalProperties: false,
    },
  },
  {
    name: "acknowledge",
    title: "Acknowledge a message",
    description:
      "Mark one inbox message as processed, so unread_only stops returning it. Idempotent: acknowledging the same message twice succeeds and changes nothing the second time. Use the reply's message_id. Administrators can acknowledge replies across devices. An unknown or out-of-scope message ID returns message_not_found.",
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
      return await listDevices(ctx);
    case "list_bots":
      return listBots(args, ctx);
    case "send_message":
      return await sendMessage(args, ctx);
    case "list_messages":
      return listMessages(args, ctx);
    case "get_message":
      return getMessage(args, ctx);
    case "get_message_status":
      return getMessageStatus(args, ctx);
    case "acknowledge":
      return acknowledge(args, ctx);
    default:
      return error("unknown_tool", `No tool named ${name}.`);
  }
}

async function listDevices(ctx: ToolContext): Promise<ToolResult> {
  const candidates =
    ctx.admin || ctx.listAllDevices
      ? ctx.store.listDevices()
      : [ctx.store.getDevice(ctx.principal.deviceId)].flatMap((device) => (device ? [device] : []));
  const live = candidates.filter((device) => isLive(device, ctx));
  // The same re-read list_bots does, so the two tools cannot disagree about a
  // silent device: a timeout is not stored, only the answer of this call.
  const failures = await refreshConnected(
    live.map((device) => device.device_id),
    ctx,
  );
  const devices = live.map((device) => deviceView(device, ctx, failures.get(device.device_id)));
  return ok({ devices });
}

/**
 * The only presence check the tools use. list_devices, list_bots and
 * send_message all call it, so a device is either listed and sendable or
 * neither (core/presence.ts).
 */
function isLive(device: DeviceRecord, ctx: ToolContext): boolean {
  return isDeviceLive({
    connected: ctx.isDeviceConnected(device.device_id),
    lastSeen: device.last_seen,
    now: ctx.now,
    graceSeconds: ctx.deviceGraceSeconds,
  });
}

/**
 * Re-read the bot list of every connected device in `deviceIds`, all at once,
 * each bounded by the same wait. Its answer is stored by the router, so after
 * this the stored list is the live one (or, on failure, the last one, which
 * the caller reports as stale).
 */
async function refreshConnected(
  deviceIds: readonly string[],
  ctx: ToolContext,
): Promise<Map<string, RefreshOutcome>> {
  const outcomes = new Map<string, RefreshOutcome>();
  await Promise.all(
    deviceIds.map(async (deviceId) => {
      if (!ctx.isDeviceConnected(deviceId)) return;
      outcomes.set(deviceId, await ctx.refreshBots(deviceId));
    }),
  );
  return outcomes;
}

/** Every device id the store knows: the reach of an admin principal. */
function knownDeviceIds(ctx: ToolContext): string[] {
  return ctx.store.listDevices().map((device) => device.device_id);
}

async function listBots(args: Record<string, unknown>, ctx: ToolContext): Promise<ToolResult> {
  const scope = resolveDeviceScope(ctx.principal, args.device_id, {
    admin: ctx.admin,
    allDeviceIds: knownDeviceIds(ctx),
  });
  if (!scope.ok) return error(scope.code, scope.message, scope.status);
  const requested =
    typeof args.device_id === "string" && args.device_id !== "" ? args.device_id : null;

  // A failed re-read is not fatal: the stored list is returned with stale.
  const failures = await refreshConnected(scope.deviceIds, ctx);

  const bots: Record<string, unknown>[] = [];
  const devices: Record<string, unknown>[] = [];
  for (const deviceId of scope.deviceIds) {
    const device = ctx.store.getDevice(deviceId);
    if (!device || !isLive(device, ctx)) continue;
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

async function sendMessage(args: Record<string, unknown>, ctx: ToolContext): Promise<ToolResult> {
  if (ctx.admin && args.device_id !== undefined && typeof args.device_id !== "string") {
    return error("invalid_device_id", "device_id must be a string.", 400);
  }
  const validation = validateSendMessage(args);
  if (!validation.ok) return error(validation.code, validation.message, validation.status);
  const input = validation.value;

  const target = resolveSendTarget({
    principal: ctx.principal,
    admin: ctx.admin,
    requested: args.device_id,
    knownDeviceIds: knownDeviceIds(ctx),
  });
  if (!target.ok) return error(target.code, target.message, target.status);
  const deviceId = target.deviceId;

  const targetDevice = ctx.store.getDevice(deviceId);
  if (!targetDevice || !isLive(targetDevice, ctx)) {
    return error(
      "device_not_live",
      "No live device with this id: it was not seen within the grace period (10 minutes by default) or was never registered. The daemon must connect again before it can receive messages.",
      404,
    );
  }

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

  // The same bot list list_bots reports: a connected device is re-read first,
  // so a bot that was deleted in Orca is refused here, not queued.
  await refreshConnected([deviceId], ctx);

  const resolved = resolveBotRecipient({
    principal: ctx.principal,
    bots: ctx.store.listBots(deviceId),
    botId: input.bot_id,
    admin: ctx.admin,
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
  const direction = parseDirection(args.direction);
  if (!direction.ok) return direction.result;

  const unreadOnly = args.unread_only === true;
  if (unreadOnly && direction.value === "sent") {
    return error(
      "invalid_unread_only",
      "unread_only applies to received messages; a request is never unread.",
      400,
    );
  }

  let conversation: string | undefined;
  if (args.conversation !== undefined) {
    if (typeof args.conversation !== "string" || !isMessageId(args.conversation)) {
      return error("invalid_message_id", "conversation must be a message id (msg_...).", 400);
    }
    conversation = args.conversation;
  }

  let botId: string | undefined;
  if (args.bot_id !== undefined) {
    if (direction.value !== "sent") {
      return error("invalid_bot_id", "bot_id narrows requests; pass direction: \"sent\".", 400);
    }
    if (typeof args.bot_id !== "string" || args.bot_id === "") {
      return error("invalid_bot_id", "bot_id must be a bot UUID.", 400);
    }
    botId = args.bot_id;
  }

  let cursor: MessageCursor | undefined;
  if (args.cursor !== undefined) {
    const decoded = decodeCursor(args.cursor);
    if (!decoded.ok) return error(decoded.code, decoded.message, 400);
    cursor = decoded.cursor;
  }

  const thread = conversation ? conversationThread(ctx, conversation) : undefined;
  if (thread && !thread.ok) return thread.result;

  const page = ctx.store.listMessages({
    // An admin reads every device's rows; everyone else only its own.
    ...(ctx.admin ? {} : { deviceId: ctx.principal.deviceId }),
    direction: direction.value,
    ...(unreadOnly ? { unreadOnly: true } : {}),
    ...(thread?.ok ? { conversationRoot: thread.root } : {}),
    ...(botId ? { botId } : {}),
    ...(cursor ? { cursor } : {}),
    limit: clampLimit(typeof args.limit === "number" ? args.limit : undefined),
  });
  const messages = page.records.map(listMessage);
  return ok({ messages, next_cursor: page.nextCursor });
}

/**
 * Resolve `conversation`: give it any message of a thread and it finds the
 * root request, so a reply id and a request id select the same thread.
 * A message outside this device's rows is refused like an unknown id (the tool
 * must not become an existence oracle), unless the caller is an admin.
 */
function conversationThread(
  ctx: ToolContext,
  messageId: string,
): { ok: true; root: string } | { ok: false; result: ToolResult } {
  const record = ctx.store.getMessage(ctx.principal.deviceId, messageId);
  const anyDevice = record ?? (ctx.admin ? ctx.store.findMessage(messageId) : null);
  if (!anyDevice) {
    return { ok: false, result: error("message_not_found", "No such message for this device.", 404) };
  }
  return { ok: true, root: anyDevice.direction === "received" ? anyDevice.reply_to : anyDevice.id };
}

function parseDirection(
  raw: unknown,
): { ok: true; value: MessageDirection } | { ok: false; result: ToolResult } {
  if (raw === undefined || raw === null) return { ok: true, value: "received" };
  if (raw !== "received" && raw !== "sent") {
    return {
      ok: false,
      result: error("invalid_direction", "direction must be \"received\" or \"sent\".", 400),
    };
  }
  return { ok: true, value: raw };
}

function getMessage(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const found = loadOwnMessage(args, ctx);
  if (!found.ok) return found.result;
  return ok({ message: publicMessage(found.record) });
}

function getMessageStatus(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const found = loadOwnMessage(args, ctx);
  if (!found.ok) return found.result;
  if (found.record.direction !== "sent") {
    // A received message has no delivery state: its request owns that.
    return error(
      "message_not_a_request",
      "get_message_status describes requests (direction: sent); use get_message or acknowledge for an inbox message.",
      409,
    );
  }
  const record = found.record;
  return ok({
    message_id: record.id,
    state: record.state,
    terminal: isTerminal(record.state),
    attempts: record.attempts,
    orca_message_id: record.orca_message_id ?? null,
    has_reply: ctx.store.countReplies(record.device_id, record.id) > 0,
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

/**
 * `acknowledge`: the Remote side's record that it processed an inbox message.
 * Writing `read: true` twice is the same state, so repeating the call is
 * success — a retried MCP call must not fail.
 */
function acknowledge(args: Record<string, unknown>, ctx: ToolContext): ToolResult {
  const found = loadOwnMessage(args, ctx);
  if (!found.ok) return found.result;
  if (found.record.direction !== "received") {
    return error(
      "message_not_acknowledgeable",
      "Only a received message can be acknowledged; a request has no unread state.",
      409,
    );
  }
  ctx.store.setMessageRead(found.record.device_id, found.record.id, true, ctx.now);
  return ok({ message_id: found.record.id, read: true });
}

function loadOwnMessage(
  args: Record<string, unknown>,
  ctx: ToolContext,
): { ok: true; record: MessageRecord } | { ok: false; result: ToolResult } {
  const messageId = typeof args.message_id === "string" ? args.message_id : "";
  if (!isMessageId(messageId)) {
    return { ok: false, result: error("invalid_message_id", "message_id must look like msg_...", 400) };
  }
  const record =
    ctx.store.getMessage(ctx.principal.deviceId, messageId) ??
    (ctx.admin ? ctx.store.findMessage(messageId) : null);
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

