/**
 * MessageRouter — one SQLite-backed Durable Object that owns every device, bot
 * snapshot and message, and holds each device's daemon connection through the
 * WebSocket Hibernation API.
 *
 * Why one router rather than one DO per device: `list_devices` and the daemon
 * connection lifecycle are cross-device concerns, and a single instance makes
 * the authorisation boundary one place (`device_id` from the socket attachment).
 *
 * Wire frames: src/protocol.ts. Device isolation: every message query is scoped
 * by the device id carried in the socket tag/attachment, never by frame content.
 */

import { DurableObject } from "cloudflare:workers";

import { clampObservedAt, type RefreshOutcome } from "./core/discovery.js";
import { applyAck, applyNack, createReceivedMessage } from "./core/messages.js";
import {
  DEFAULT_ACK_TIMEOUT_SECONDS,
  DEFAULT_DISPATCH_BATCH,
  DEFAULT_MAX_ATTEMPTS,
  DEFAULT_TTL_SECONDS,
  IllegalAckError,
  isAckOverdue,
  isExpired,
  markDispatching,
  markExpired,
  markReplyReceived,
  markRetry,
  markUnknown,
  newMessageId,
  type MessageRecord,
  type RequestMessage,
} from "./core/messages.js";
import { MessageTransitionError } from "./core/state.js";
import type { BotRecord, Principal } from "./core/authorization.js";
import { handleJsonRpc, parseJsonRpcBody } from "./mcp.js";
import {
  buildDispatchFrame,
  encodeFrame,
  parseDaemonFrame,
  PROTOCOL_VERSION,
  type BotSnapshot,
  type RouterFrame,
} from "./protocol.js";
import {
  DEFAULT_BOTS_REFRESH_TIMEOUT_SECONDS,
  DEFAULT_BOTS_STALE_SECONDS,
} from "./limits.js";
import { expiredDeviceIds, DEFAULT_DEVICE_GRACE_SECONDS } from "./core/presence.js";
import { createSqlStore, SCHEMA, type RelayStore, type SqlRow } from "./store.js";
import type { ToolContext } from "./tools.js";

export const ROUTER_NAME = "router";
export const MAX_MCP_BODY_BYTES = 1024 * 1024;
export const ALARM_INTERVAL_MS = 5 * 60 * 1000;
export const EXPIRY_SWEEP_LIMIT = 200;

type RefreshWaiter = (outcome: RefreshOutcome) => void;

interface SocketAttachment {
  deviceId: string;
  clientId: string;
  connectedAt: string;
}

export class MessageRouter extends DurableObject<Env> {
  private readonly store: RelayStore;
  /** In-flight `bots_refresh` waits, per device (in memory: they live one call). */
  private readonly pendingBotsRefresh = new Map<string, Set<RefreshWaiter>>();

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const sql = ctx.storage.sql;
    ctx.blockConcurrencyWhile(async () => {
      for (const statement of SCHEMA) sql.exec(statement);
    });
    this.store = createSqlStore(sql);
  }

  override async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname === "/ws") return this.openSocket(request);
    if (url.pathname === "/mcp" && request.method === "POST") return this.handleMcp(request);
    return json({ error: { code: "not_found", message: `No op ${url.pathname}.` } }, 404);
  }

  // ------------------------------------------------------------------- MCP

  private async handleMcp(request: Request): Promise<Response> {
    const principal = principalFromHeaders(request.headers);
    if (!principal) {
      return json(
        { error: { code: "missing_device", message: "The Worker must set x-relay-device." } },
        400,
      );
    }
    const body = await request.text();
    if (body.length > MAX_MCP_BODY_BYTES) {
      return json({ error: { code: "body_too_large", message: "Max 1 MiB." } }, 413);
    }
    const now = new Date().toISOString();
    this.store.touchDevice(principal.deviceId, now);
    this.sweepExpiredDevices(now);

    // The Worker sets this only from RELAY_MCP_ADMINS and only on /mcp, so a
    // daemon's `/ws/device` request can never widen its own reach.
    const admin = request.headers.get("x-relay-admin") === "1";
    const listAllDevices = request.headers.get("x-relay-list-all-devices") === "1";
    const ctx = this.toolContext(principal, now, { admin, listAllDevices });
    const parsed = parseJsonRpcBody(body);
    if (!parsed.ok) return json(parsed.response, 200);

    const response = await handleJsonRpc(parsed.message, ctx);
    if (response === null) {
      return new Response(null, { status: 202, headers: { "mcp-protocol-version": "2025-06-18" } });
    }
    return json(response, 200, { "mcp-protocol-version": "2025-06-18" });
  }

  private toolContext(
    principal: Principal,
    now: string,
    permissions: Pick<ToolContext, "admin" | "listAllDevices">,
  ): ToolContext {
    return {
      store: this.store,
      principal,
      ...permissions,
      now,
      ttlSeconds: this.ttlSeconds(),
      botsStaleSeconds: this.botsStaleSeconds(),
      deviceGraceSeconds: this.deviceGraceSeconds(),
      isDeviceConnected: (deviceId) => this.openSockets(deviceId).length > 0,
      wakeDevice: (deviceId) => {
        this.ctx.waitUntil(this.deliverQueued(deviceId));
      },
      refreshBots: (deviceId) => this.requestBotsRefresh(deviceId),
    };
  }

  // --------------------------------------------------------------- sockets

  private openSocket(request: Request): Response {
    const deviceId = request.headers.get("x-relay-device") ?? "";
    const clientId = request.headers.get("x-relay-client") ?? "";
    if (!deviceId) {
      return json({ error: { code: "missing_device", message: "No verified device." } }, 400);
    }
    if ((request.headers.get("upgrade") ?? "").toLowerCase() !== "websocket") {
      return json(
        { error: { code: "upgrade_required", message: "Connect with a WebSocket upgrade." } },
        426,
      );
    }

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [deviceId]);
    const now = new Date().toISOString();
    const attachment: SocketAttachment = { deviceId, clientId, connectedAt: now };
    server.serializeAttachment(attachment);
    this.store.upsertDevice({
      device_id: deviceId,
      client_id: clientId,
      connected_at: now,
      last_seen: now,
    });
    this.ctx.waitUntil(this.deliverQueued(deviceId));
    return new Response(null, { status: 101, webSocket: client });
  }

  /**
   * Ask one connected device for a fresh bot list and wait a bounded time.
   *
   * The wait is a convenience for `list_bots` with refresh: the answer is
   * stored whenever it arrives (even after this promise gave up), so a slow
   * `orca bot list` loses nothing but the freshness of one answer. Waiters are
   * per device, so two concurrent refreshes share one answer instead of
   * stealing each other's.
   */
  private requestBotsRefresh(deviceId: string): Promise<RefreshOutcome> {
    const sockets = this.openSockets(deviceId);
    if (sockets.length === 0) {
      return Promise.resolve({
        ok: false,
        code: "device_offline",
        reason: "the device has no open socket",
      });
    }
    const payload = encodeFrame({ type: "bots_refresh" });
    let sent = false;
    for (const socket of sockets) {
      try {
        socket.send(payload);
        sent = true;
      } catch {
        // try the next socket
      }
    }
    if (!sent) {
      return Promise.resolve({
        ok: false,
        code: "socket_send_failed",
        reason: "no socket accepted the request",
      });
    }

    return new Promise<RefreshOutcome>((resolve) => {
      const waiters = this.pendingBotsRefresh.get(deviceId) ?? new Set<RefreshWaiter>();
      this.pendingBotsRefresh.set(deviceId, waiters);
      let timer: ReturnType<typeof setTimeout> | undefined;
      const finish: RefreshWaiter = (outcome) => {
        if (!waiters.delete(finish)) return;
        if (waiters.size === 0) this.pendingBotsRefresh.delete(deviceId);
        if (timer !== undefined) clearTimeout(timer);
        resolve(outcome);
      };
      const limit = this.botsRefreshTimeoutSeconds();
      timer = setTimeout(() => {
        finish({
          ok: false,
          code: "refresh_timeout",
          reason: `no bots_snapshot within ${limit}s`,
        });
      }, limit * 1000);
      waiters.add(finish);
    });
  }

  private resolveBotsRefresh(deviceId: string, outcome: RefreshOutcome): void {
    const waiters = this.pendingBotsRefresh.get(deviceId);
    if (!waiters) return;
    for (const finish of [...waiters]) finish(outcome);
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const attachment = readAttachment(ws);
    if (!attachment) {
      send(ws, { type: "error", code: "unbound_socket", message: "No device attachment." });
      return;
    }
    const parsed = parseDaemonFrame(typeof message === "string" ? message : "");
    if (!parsed.ok) {
      send(ws, { type: "error", code: parsed.code, message: parsed.message });
      return;
    }
    const now = new Date().toISOString();
    const frame = parsed.frame;
    this.store.touchDevice(attachment.deviceId, now);

    try {
      switch (frame.type) {
        case "hello": {
          const device = this.store.getDevice(attachment.deviceId);
          this.store.upsertDevice({
            device_id: attachment.deviceId,
            client_id: attachment.clientId,
            ...(frame.device?.name ? { name: frame.device.name } : {}),
            ...(frame.device?.platform ? { platform: frame.device.platform } : {}),
            connected_at: device?.connected_at ?? now,
            last_seen: now,
          });
          // A hello without observed_at claims no observation (the daemon could
          // not read `orca bot list`): keep the stored snapshot and its time
          // instead of replacing them with an empty list.
          if (frame.observed_at !== undefined) {
            this.store.recordBotsSnapshot(
              attachment.deviceId,
              botRecords(attachment.deviceId, frame.bots),
              clampObservedAt(frame.observed_at, now),
            );
          }
          const queued = this.store.listQueued(attachment.deviceId, 1).length;
          send(ws, {
            type: "welcome",
            protocol: PROTOCOL_VERSION,
            device_id: attachment.deviceId,
            queued,
            bots: this.store.listBots(attachment.deviceId).length,
          });
          await this.deliverQueued(attachment.deviceId);
          return;
        }

        case "bots_snapshot": {
          // The answer to bots_refresh. Stored even when no request is pending:
          // a late answer is still a real observation (the router stops waiting
          // after a limit, it does not declare the daemon's read invalid).
          this.store.recordBotsSnapshot(
            attachment.deviceId,
            botRecords(attachment.deviceId, frame.bots),
            clampObservedAt(frame.observed_at, now),
          );
          this.resolveBotsRefresh(attachment.deviceId, { ok: true });
          return;
        }

        case "bots_refresh_failed": {
          // Keep the snapshot, mark it doubtful until the next observation.
          this.store.setBotsRefreshError(attachment.deviceId, `${frame.code}: ${frame.reason}`);
          this.resolveBotsRefresh(attachment.deviceId, {
            ok: false,
            code: frame.code,
            reason: frame.reason,
          });
          return;
        }

        case "ping":
          send(ws, { type: "pong" });
          return;

        case "ack": {
          const record = requestFor(this.store, attachment.deviceId, frame.message_id);
          if (!record) {
            send(ws, { type: "error", code: "unknown_message", message: frame.message_id });
            return;
          }
          const next = applyAck(record, {
            stage: frame.stage,
            now,
            ...(frame.stage === "orca" ? { orca_message_id: frame.orca_message_id } : {}),
          });
          this.store.updateMessage(next);
          send(ws, {
            type: "ack_recorded",
            stage: frame.stage,
            message_id: next.id,
            state: next.state,
          });
          return;
        }

        case "nack": {
          const record = requestFor(this.store, attachment.deviceId, frame.message_id);
          if (!record) {
            send(ws, { type: "error", code: "unknown_message", message: frame.message_id });
            return;
          }
          const next = applyNack(record, {
            code: frame.code,
            reason: frame.reason,
            now,
            maxAttempts: this.maxAttempts(),
          });
          this.store.updateMessage(next);
          await this.ensureAlarm();
          send(ws, {
            type: "ack_recorded",
            stage: "daemon",
            message_id: next.id,
            state: next.state,
          });
          return;
        }

        case "reply": {
          const request = this.store.getMessage(attachment.deviceId, frame.request_id);
          if (!request || request.direction !== "sent") {
            send(ws, { type: "error", code: "unknown_message", message: frame.request_id });
            return;
          }
          // The answer is a message of its own: one request gets as many as the
          // bot sends (answer, progress, error). Only the FIRST one moves the
          // request; later ones must not look like an illegal transition.
          const next =
            request.state === "reply_received" ? request : markReplyReceived(request, now);
          const received = createReceivedMessage({
            id: newMessageId(),
            deviceId: attachment.deviceId,
            replyTo: request.id,
            kind: frame.kind,
            body: frame.body,
            ...(frame.orca_message_id ? { orcaMessageId: frame.orca_message_id } : {}),
            ...(frame.from_handle ? { fromHandle: frame.from_handle } : {}),
            now,
          });
          this.store.insertMessage(received);
          if (next !== request) this.store.updateMessage(next);
          send(ws, {
            type: "ack_recorded",
            stage: "orca",
            message_id: next.id,
            state: next.state,
          });
          return;
        }
      }
    } catch (error) {
      if (error instanceof MessageTransitionError || error instanceof IllegalAckError) {
        send(ws, { type: "error", code: "illegal_transition", message: error.message });
        return;
      }
      send(ws, {
        type: "error",
        code: "router_error",
        message: error instanceof Error ? error.message : "unknown router error",
      });
    }
  }

  override async webSocketClose(ws: WebSocket): Promise<void> {
    const attachment = readAttachment(ws);
    if (attachment) this.store.touchDevice(attachment.deviceId, new Date().toISOString());
    closeQuietly(ws, 1000, "closed");
  }

  override async webSocketError(ws: WebSocket): Promise<void> {
    closeQuietly(ws, 1011, "socket error");
  }

  // -------------------------------------------------------------- dispatch

  private openSockets(deviceId: string): WebSocket[] {
    return this.ctx
      .getWebSockets(deviceId)
      .filter((socket) => socket.readyState === 1 /* OPEN */);
  }

  /**
   * Send every queued message for one device. If the device is offline the rows
   * stay queued (that is the offline path: reconnect replays them).
   */
  private async deliverQueued(deviceId: string): Promise<{ dispatched: number }> {
    const sockets = this.openSockets(deviceId);
    if (sockets.length === 0) {
      await this.ensureAlarm();
      return { dispatched: 0 };
    }
    const queued = this.store.listQueued(deviceId, this.dispatchBatch());
    let dispatched = 0;
    for (const record of queued) {
      const now = new Date().toISOString();
      if (isExpired(record, { now, ttl_seconds: this.ttlSeconds() })) {
        // Past its deadline: the daemon would refuse the frame (dispatch_expired),
        // and the expiry sweep will reach it anyway. Do not send it.
        this.store.updateMessage(markExpired(record, { reason: "ttl", now }));
        continue;
      }
      const next = markDispatching(record, now);
      this.store.updateMessage(next);
      const frame = encodeFrame(buildDispatchFrame(next, next.attempts, this.ttlSeconds()));
      let sent = false;
      for (const socket of sockets) {
        try {
          socket.send(frame);
          sent = true;
        } catch {
          // try the next socket; if none works the message goes back to queued
        }
      }
      if (!sent) {
        this.store.updateMessage(markRetry(next, { reason: "socket_send_failed", now }));
        break;
      }
      dispatched += 1;
    }
    await this.ensureAlarm();
    return { dispatched };
  }

  // ----------------------------------------------------------------- alarm

  override async alarm(): Promise<void> {
    const now = new Date().toISOString();
    const cutoff = new Date(Date.now() - this.ttlSeconds() * 1000).toISOString();
    for (const record of this.store.listExpirable(cutoff, EXPIRY_SWEEP_LIMIT)) {
      if (!isExpired(record, { now, ttl_seconds: this.ttlSeconds() })) continue;
      this.store.updateMessage(markExpired(record, { reason: "ttl", now }));
    }

    // ACK loss (C-7): the dispatch went out and no ack came back. Re-queue it
    // while attempts remain, and never call it delivered. The re-send keeps the
    // message id, so the daemon deduplicates: if the Orca CLI did run, the
    // daemon only repeats the ack and sends nothing twice.
    const ackCutoff = new Date(Date.now() - this.ackTimeoutSeconds() * 1000).toISOString();
    for (const record of this.store.listOverdueDispatching(ackCutoff, EXPIRY_SWEEP_LIMIT)) {
      if (!isAckOverdue(record, { now, timeout_seconds: this.ackTimeoutSeconds() })) continue;
      const next =
        record.attempts >= this.maxAttempts()
          ? markUnknown(record, { reason: "ack_timeout", now })
          : markRetry(record, { reason: "ack_timeout", now });
      this.store.updateMessage(next);
    }

    const deviceRows = this.ctx.storage.sql
      .exec<SqlRow>(`SELECT DISTINCT device_id FROM messages WHERE state = 'queued'`)
      .toArray();
    for (const row of deviceRows) {
      if (typeof row.device_id === "string") await this.deliverQueued(row.device_id);
    }

    if (this.hasLiveWork()) {
      await this.ctx.storage.setAlarm(Date.now() + ALARM_INTERVAL_MS);
    }
  }

  private hasLiveWork(): boolean {
    const row = this.ctx.storage.sql
      .exec<SqlRow>(
        `SELECT COUNT(*) AS n FROM messages
         WHERE state IN ('queued','dispatching','delivered','accepted')`,
      )
      .toArray()[0];
    return typeof row?.n === "number" && row.n > 0;
  }

  private async ensureAlarm(): Promise<void> {
    const scheduled = await this.ctx.storage.getAlarm();
    if (scheduled === null) {
      await this.ctx.storage.setAlarm(Date.now() + ALARM_INTERVAL_MS);
    }
  }

  // -------------------------------------------------------------- settings

  private ttlSeconds(): number {
    const raw = Number(this.env.RELAY_TTL_SECONDS);
    return Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_TTL_SECONDS;
  }

  private maxAttempts(): number {
    const raw = Number(this.env.RELAY_MAX_ATTEMPTS);
    return Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_MAX_ATTEMPTS;
  }

  private botsStaleSeconds(): number {
    const raw = Number(this.env.RELAY_BOTS_STALE_SECONDS);
    return Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_BOTS_STALE_SECONDS;
  }

  private deviceGraceSeconds(): number {
    const raw = Number(this.env.RELAY_DEVICE_GRACE_SECONDS);
    return Number.isFinite(raw) && raw >= 0 ? raw : DEFAULT_DEVICE_GRACE_SECONDS;
  }

  /**
   * Lazy deletion of devices whose grace has passed (core/presence.ts). It runs
   * at the start of every MCP call, so a stale row is never read; a connected
   * device is never deleted.
   */
  private sweepExpiredDevices(now: string): void {
    const expired = expiredDeviceIds(
      this.store.listDevices(),
      (deviceId) => this.openSockets(deviceId).length > 0,
      now,
      this.deviceGraceSeconds(),
    );
    for (const deviceId of expired) this.store.deleteDevice(deviceId);
  }

  private botsRefreshTimeoutSeconds(): number {
    const raw = Number(this.env.RELAY_BOTS_REFRESH_TIMEOUT_SECONDS);
    return Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_BOTS_REFRESH_TIMEOUT_SECONDS;
  }

  private ackTimeoutSeconds(): number {
    const raw = Number(this.env.RELAY_ACK_TIMEOUT_SECONDS);
    return Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_ACK_TIMEOUT_SECONDS;
  }

  private dispatchBatch(): number {
    const raw = Number(this.env.RELAY_DISPATCH_BATCH);
    return Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_DISPATCH_BATCH;
  }
}

/** Exported for tests: records as the router sees them. */
export type { MessageRecord };

function principalFromHeaders(headers: Headers): Principal | null {
  const deviceId = headers.get("x-relay-device") ?? "";
  const clientId = headers.get("x-relay-client") ?? "";
  const via = headers.get("x-relay-via");
  if (!deviceId) return null;
  return {
    deviceId,
    clientId,
    via: via === "stub" ? "stub" : "access-jwt",
  };
}

/** The request behind an id, or null when the id is unknown or an inbox message. */
function requestFor(store: RelayStore, deviceId: string, messageId: string): RequestMessage | null {
  const record = store.getMessage(deviceId, messageId);
  return record && record.direction === "sent" ? record : null;
}

function botRecords(deviceId: string, bots: readonly BotSnapshot[]): BotRecord[] {
  return bots.map((bot) => ({
    device_id: deviceId,
    bot_id: bot.bot_id,
    name: bot.name,
    ...(bot.specialty ? { specialty: bot.specialty } : {}),
    ...(bot.paused ? { paused: true } : {}),
  }));
}

function readAttachment(ws: WebSocket): SocketAttachment | null {
  try {
    const raw: unknown = ws.deserializeAttachment();
    if (!raw || typeof raw !== "object") return null;
    const attachment = raw as Record<string, unknown>;
    if (typeof attachment.deviceId !== "string" || attachment.deviceId === "") return null;
    return {
      deviceId: attachment.deviceId,
      clientId: typeof attachment.clientId === "string" ? attachment.clientId : "",
      connectedAt:
        typeof attachment.connectedAt === "string"
          ? attachment.connectedAt
          : new Date().toISOString(),
    };
  } catch {
    return null;
  }
}

function send(ws: WebSocket, frame: RouterFrame): void {
  try {
    ws.send(encodeFrame(frame));
  } catch {
    // A closed socket is not an error the router can act on; the message state
    // already reflects that delivery has not been acknowledged.
  }
}

function closeQuietly(ws: WebSocket, code: number, reason: string): void {
  try {
    ws.close(code, reason);
  } catch {
    // already closed
  }
}

function json(
  body: Record<string, unknown>,
  status: number,
  extraHeaders: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8", ...extraHeaders },
  });
}
