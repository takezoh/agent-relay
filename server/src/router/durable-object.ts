/**
 * MessageRouter: one SQLite-backed Durable Object that owns every device, Agent
 * list and message, and holds every device's WebSocket through the Hibernation
 * API.
 *
 * It has one entrance, `/ws`, and it is internal: the Worker entry reaches it
 * after authenticating a daemon on `/ws/device`, and the Remote MCP device
 * reaches it through the Durable Object binding. Either way the caller sets
 * `x-relay-device`, and that is the only place a device id comes from. There
 * is no MCP endpoint here: MCP is the Remote MCP device's business.
 *
 * The router keeps no delivery state. A message is delivered when it is stored
 * (router/app/ops.ts); `notify` frames are hints it does not track; nothing is
 * retried, so there is no alarm.
 */

import { DurableObject } from "cloudflare:workers";

import { readSettings, type RelaySettings } from "../config.js";
import {
  encodeFrame,
  parseDeviceFrame,
  PROTOCOL_VERSION,
  type DeviceFrame,
  type RouterFrame,
} from "../wire.js";
import { runOp } from "./app/ops.js";
import { isDeviceId } from "./core/address.js";
import { clampObservedAt, unreachableDeviceIds, type RefreshOutcome } from "./core/directory.js";
import { newMessageId, retentionCutoff } from "./core/messaging.js";
import { resyncTargets } from "./core/notify.js";
import { createSqlStore, SCHEMA, type StorePort } from "./store.js";

export const ROUTER_NAME = "router";
/** Set by the trusted caller (Worker entry or Remote MCP device): the device id. */
export const DEVICE_HEADER = "x-relay-device";
/** How many expired messages one frame deletes at most. */
export const RETENTION_SWEEP_LIMIT = 200;

type RefreshWaiter = (outcome: RefreshOutcome) => void;

interface SocketAttachment {
  deviceId: string;
  connectedAt: string;
  /** Set once hello was accepted on this socket. */
  greeted: boolean;
}

export class MessageRouter extends DurableObject<Env> {
  private readonly store: StorePort;
  /** In-flight `agents_refresh` waits, per device (they live one call). */
  private readonly pendingRefresh = new Map<string, Set<RefreshWaiter>>();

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
    return json({ error: { code: "not_found", message: `No op ${url.pathname}.` } }, 404);
  }

  private settings(): RelaySettings {
    return readSettings(this.env);
  }

  // --------------------------------------------------------------- sockets

  private openSocket(request: Request): Response {
    const deviceId = request.headers.get(DEVICE_HEADER) ?? "";
    if (!isDeviceId(deviceId)) {
      return json({ error: { code: "missing_device", message: "No verified device." } }, 400);
    }
    if ((request.headers.get("upgrade") ?? "").toLowerCase() !== "websocket") {
      return json({ error: { code: "upgrade_required", message: "Connect with a WebSocket upgrade." } }, 426);
    }
    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [deviceId]);
    const now = new Date().toISOString();
    const attachment: SocketAttachment = { deviceId, connectedAt: now, greeted: false };
    server.serializeAttachment(attachment);
    this.store.upsertDevice({ device_id: deviceId, connected_at: now, last_seen: now });
    return new Response(null, { status: 101, webSocket: client });
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const attachment = readAttachment(ws);
    if (!attachment) {
      send(ws, { type: "error", code: "unbound_socket", message: "No device attachment." });
      return;
    }
    const parsed = parseDeviceFrame(typeof message === "string" ? message : "");
    if (!parsed.ok) {
      send(ws, { type: "error", code: parsed.code === "unknown_frame" ? "unknown_frame" : "bad_frame", message: parsed.message });
      return;
    }
    const now = new Date().toISOString();
    const settings = this.settings();
    this.store.touchDevice(attachment.deviceId, now);
    this.maintain(now, settings);

    const frame = parsed.frame;
    if (!attachment.greeted && frame.type !== "hello" && frame.type !== "ping") {
      send(ws, { type: "error", code: "hello_required", message: "Send hello first." });
      return;
    }
    try {
      await this.handle(ws, attachment, frame, now, settings);
    } catch (error) {
      send(ws, {
        type: "error",
        code: "router_error",
        message: error instanceof Error ? error.message : "unknown router error",
      });
    }
  }

  private async handle(
    ws: WebSocket,
    attachment: SocketAttachment,
    frame: DeviceFrame,
    now: string,
    settings: RelaySettings,
  ): Promise<void> {
    const deviceId = attachment.deviceId;
    switch (frame.type) {
      case "hello": {
        if (frame.protocol !== PROTOCOL_VERSION) {
          send(ws, {
            type: "error",
            code: "protocol_mismatch",
            message: `This router speaks protocol ${PROTOCOL_VERSION}; the device sent ${frame.protocol}.`,
          });
          closeQuietly(ws, 1002, "protocol mismatch");
          return;
        }
        this.store.upsertDevice({
          device_id: deviceId,
          ...(frame.device.name ? { name: frame.device.name } : {}),
          ...(frame.device.platform ? { platform: frame.device.platform } : {}),
          ...(frame.device.version ? { version: frame.device.version } : {}),
          connected_at: attachment.connectedAt,
          last_seen: now,
        });
        // A hello without observed_at claims no observation: keep the list.
        if (frame.observed_at !== undefined) {
          this.store.replaceAgents(deviceId, frame.agents, clampObservedAt(frame.observed_at, now));
        }
        ws.serializeAttachment({ ...attachment, greeted: true } satisfies SocketAttachment);
        const declared = this.store.listAgents(deviceId).map((agent) => agent.agent_id);
        send(ws, { type: "welcome", protocol: PROTOCOL_VERSION, device_id: deviceId, agents: declared.length });
        // Resync: a notify lost while the device was away is made good here.
        const unread = this.store.agentsWithUnread(deviceId, retentionCutoff(now, settings.retentionSeconds));
        for (const agentId of resyncTargets(declared, unread)) {
          send(ws, { type: "notify", agent_id: agentId });
        }
        return;
      }

      case "agents_snapshot":
        // Stored even when no refresh is pending: a late answer is still a real
        // observation, and a device may send it whenever its Agents change.
        this.store.replaceAgents(deviceId, frame.agents, clampObservedAt(frame.observed_at, now));
        this.resolveRefresh(deviceId, { ok: true });
        return;

      case "agents_refresh_failed":
        this.store.setAgentsRefreshError(deviceId, `${frame.code}: ${frame.reason}`);
        this.resolveRefresh(deviceId, { ok: false, code: frame.code, reason: frame.reason });
        return;

      case "agent_call": {
        const result = await runOp(frame.op, frame.args, {
          store: this.store,
          caller: { device_id: deviceId, agent_id: frame.agent_id },
          now,
          settings,
          isConnected: (id) => this.openSockets(id).length > 0,
          refreshAgents: (id) => this.requestRefresh(id, settings),
          notify: (id, agentId) => this.notify(id, agentId),
          newMessageId,
        });
        send(ws, { type: "agent_result", call_id: frame.call_id, ...result } as RouterFrame);
        return;
      }

      case "ping":
        send(ws, { type: "pong" });
        return;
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

  // ------------------------------------------------------------- directory

  private openSockets(deviceId: string): WebSocket[] {
    return this.ctx.getWebSockets(deviceId).filter((socket) => socket.readyState === 1 /* OPEN */);
  }

  /** Fire-and-forget: a lost notify is made good by the resync on hello. */
  private notify(deviceId: string, agentId: string): void {
    const payload = encodeFrame({ type: "notify", agent_id: agentId });
    for (const socket of this.openSockets(deviceId)) {
      try {
        socket.send(payload);
      } catch {
        // the socket is going away; its reconnect resyncs
      }
    }
  }

  /**
   * Ask a connected device for its Agent list and wait a bounded time. The
   * answer is stored whenever it arrives; this only decides what the calling
   * operation reports. Waiters are per device, so concurrent calls share one
   * answer.
   */
  private requestRefresh(deviceId: string, settings: RelaySettings): Promise<RefreshOutcome> {
    const sockets = this.openSockets(deviceId);
    if (sockets.length === 0) {
      return Promise.resolve({ ok: false, code: "device_offline", reason: "the device has no open socket" });
    }
    const payload = encodeFrame({ type: "agents_refresh" });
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
      return Promise.resolve({ ok: false, code: "socket_send_failed", reason: "no socket accepted the request" });
    }
    return new Promise<RefreshOutcome>((resolve) => {
      const waiters = this.pendingRefresh.get(deviceId) ?? new Set<RefreshWaiter>();
      this.pendingRefresh.set(deviceId, waiters);
      let timer: ReturnType<typeof setTimeout> | undefined;
      const finish: RefreshWaiter = (outcome) => {
        if (!waiters.delete(finish)) return;
        if (waiters.size === 0) this.pendingRefresh.delete(deviceId);
        if (timer !== undefined) clearTimeout(timer);
        resolve(outcome);
      };
      const limit = settings.agentsRefreshTimeoutSeconds;
      timer = setTimeout(() => {
        finish({ ok: false, code: "refresh_timeout", reason: `no agents_snapshot within ${limit}s` });
      }, limit * 1000);
      waiters.add(finish);
    });
  }

  private resolveRefresh(deviceId: string, outcome: RefreshOutcome): void {
    const waiters = this.pendingRefresh.get(deviceId);
    if (!waiters) return;
    for (const finish of [...waiters]) finish(outcome);
  }

  /**
   * Lazy housekeeping on every frame: unreachable devices leave the directory,
   * and messages past retention are deleted in bounded batches. Neither changes
   * what a read sees, because every read applies the same rules itself.
   */
  private maintain(now: string, settings: RelaySettings): void {
    const gone = unreachableDeviceIds(
      this.store.listDevices(),
      (deviceId) => this.openSockets(deviceId).length > 0,
      now,
      settings.deviceGraceSeconds,
    );
    for (const deviceId of gone) this.store.deleteDevice(deviceId);
    this.store.deleteExpired(retentionCutoff(now, settings.retentionSeconds), RETENTION_SWEEP_LIMIT);
  }
}

function readAttachment(ws: WebSocket): SocketAttachment | null {
  try {
    const raw: unknown = ws.deserializeAttachment();
    if (!raw || typeof raw !== "object") return null;
    const attachment = raw as Record<string, unknown>;
    if (typeof attachment.deviceId !== "string" || attachment.deviceId === "") return null;
    return {
      deviceId: attachment.deviceId,
      connectedAt: typeof attachment.connectedAt === "string" ? attachment.connectedAt : new Date().toISOString(),
      greeted: attachment.greeted === true,
    };
  } catch {
    return null;
  }
}

function send(ws: WebSocket, frame: RouterFrame): void {
  try {
    ws.send(encodeFrame(frame));
  } catch {
    // A closed socket is not an error the router can act on.
  }
}

function closeQuietly(ws: WebSocket, code: number, reason: string): void {
  try {
    ws.close(code, reason);
  } catch {
    // already closed
  }
}

function json(body: Record<string, unknown>, status: number): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8" },
  });
}
