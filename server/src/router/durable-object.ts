/**
 * MessageRouter: one SQLite-backed Durable Object that owns every device, Agent
 * list and message, and holds every device's WebSocket through the Hibernation
 * API.
 *
 * Its device entrance, `/ws`, is internal: the Worker entry reaches it
 * after authenticating a daemon on `/device/ws`, and the Remote MCP device
 * reaches it through the Durable Object binding. Either way the caller sets
 * `x-relay-device`, and that is the only place a device id comes from. There
 * is no MCP endpoint here: MCP is the Remote MCP device's business.
 *
 * The router keeps no delivery state. A message is delivered when it is stored
 * (router/app/ops.ts); `notify` frames are hints it does not track; nothing is
 * retried, and transfer alarms collect expired attachment bytes.
 *
 * Device tools: each device's declared tool list is stored (hello,
 * tools_snapshot). A call_device_tool sends one `tool_call` to the target
 * device and waits in memory for its `tool_result`, at most the call's timeout.
 * Nothing about a call is persisted: if the socket closes or the object restarts,
 * the caller is told the outcome is unknown (or loses its own socket too).
 */

import { Transfers, transferSchema } from "./transfers.js";
import { TransferError } from "./core/transfers.js";
import { sha256 } from "../remote-mcp/dots.js";
import { DurableObject } from "cloudflare:workers";

import { handoffConfig } from "../handoff/http.js";
import { runHandoff } from "../handoff/mcp.js";
import { readSettings, type RelaySettings } from "../config.js";
import {
  encodeFrame,
  parseDeviceFrame,
  PROTOCOL_VERSION,
  type DeviceFrame,
  type RouterFrame,
} from "../wire.js";
import { runOp, type ToolCallOutcome, type ToolCallRequest } from "./app/ops.js";
import { formatAgentRef, isDeviceId } from "./core/address.js";
import { principalOf } from "./core/principal.js";
import { clampObservedAt, unreachableDeviceIds, type RefreshOutcome } from "./core/directory.js";
import { newMessageId, retentionCutoff } from "./core/messaging.js";
import { resyncTargets } from "./core/notify.js";
import { MAX_TOOL_CALLS_PER_DEVICE } from "./core/tools.js";
import { createSqlStore, SCHEMA, type StorePort } from "./store.js";

export const ROUTER_NAME = "router";
/** Set by the trusted caller (Worker entry or Remote MCP device): the device id. */
export const DEVICE_HEADER = "x-relay-device";
/** How many expired messages one frame deletes at most. */
export const RETENTION_SWEEP_LIMIT = 200;

type RefreshWaiter = (outcome: RefreshOutcome) => void;

interface PendingToolCall {
  /** The device the call went to: only it may answer. */
  deviceId: string;
  /** The socket it went on: if that socket closes, the outcome is unknown. */
  socket: WebSocket;
  finish(outcome: ToolCallOutcome): void;
}

interface SocketAttachment {
  deviceId: string;
  connectedAt: string;
  /** Set once hello was accepted on this socket. */
  greeted: boolean;
}

export class MessageRouter extends DurableObject<Env> {
  private readonly transfers: Transfers;
  private readonly store: StorePort;
  /** In-flight `agents_refresh` waits, per device (they live one call). */
  private readonly pendingRefresh = new Map<string, Set<RefreshWaiter>>();
  /** In-flight tool calls by call_id (memory only). */
  private readonly pendingTools = new Map<string, PendingToolCall>();

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const sql = ctx.storage.sql;
    ctx.blockConcurrencyWhile(async () => {
      for (const statement of [...SCHEMA, ...transferSchema]) sql.exec(statement);
    });
    this.transfers = new Transfers(ctx, env);
    this.store = createSqlStore(sql);
  }

  override async alarm() {
    await this.transfers.sweep();
  }

  override async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);
    const cap = /^\/cap\/transfers\/(tr_[a-f0-9]{32})(?:\/chunks\/(-?\d+))?$/.exec(url.pathname);
    if (cap) {
      try {
        return await this.transfers.plan(request, cap[1]!, cap[2] === undefined ? null : Number(cap[2]));
      } catch (e) {
        if (e instanceof TransferError) return Response.json({error:{code:e.code}}, {status:e.status});
        throw e;
      }
    }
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
        // The device always knows its tools: a hello without them declares none.
        this.store.replaceDeviceTools(deviceId, frame.tools ?? [], frame.skipped_tools ?? 0, now);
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

      case "tools_snapshot":
        this.store.replaceDeviceTools(deviceId, frame.tools, frame.skipped_tools, now);
        return;

      case "tool_result": {
        const pending = this.pendingTools.get(frame.call_id);
        // Only the device the call went to can answer it; a late answer is dropped.
        if (!pending || pending.deviceId !== deviceId) return;
        pending.finish(frame.ok ? { kind: "result", result: frame.result } : { kind: "refused", error: frame.error });
        return;
      }

      case "agents_refresh_failed":
        this.store.setAgentsRefreshError(deviceId, `${frame.code}: ${frame.reason}`);
        this.resolveRefresh(deviceId, { ok: false, code: frame.code, reason: frame.reason });
        return;

      case "agent_call": {
        const caller = { device_id: deviceId, agent_id: frame.agent_id };
        const handoff = deviceId.startsWith("ws:") && this.env.HANDOFF_LOCAL_AGENT === formatAgentRef(caller)
          ? handoffConfig(this.env) : undefined;
        const result = await runOp(frame.op, frame.args, {
          store: this.store,
          caller,
          principal: principalOf(deviceId),
          handoff: handoff ? (op, args) =>
            runHandoff(handoff, { kind: "local", device: deviceId, agent: frame.agent_id }, op, args) : undefined,
          transfers: this.transfers,
          now,
          settings,
          isConnected: (id) => this.openSockets(id).length > 0,
          refreshAgents: (id) => this.requestRefresh(id, settings),
          notify: (id, agentId) => this.notify(id, agentId),
          museStored: (id, createdAt, body) => {
            const probe = this.store.getMessage(this.env.MUSE_PROBE_MESSAGE ?? "");
            if (probe?.from_device !== caller.device_id || probe.from_agent !== caller.agent_id) return;
            this.ctx.waitUntil(this.notifyStoredMuse(id, createdAt, body).catch(() => {
              console.warn("Muse stored-message notification failed", id);
            }));
          },
          newMessageId,
          callTool: (id, request) => this.callTool(id, request),
        }).catch(e => {
          if (!(e instanceof TransferError)) throw e;
          return {ok:false,error:{code:e.code,message:e.message,status:e.status,missing_chunks:e.details}};
        });
        if (frame.op === "get_message" && "result" in result && typeof frame.args.message_id === "string") {
          const record = this.store.getMessage(frame.args.message_id);
          const trial = this.env.MUSE_GMAIL_TRIAL_SHA256;
          if (record && this.env.MUSE_PROBE_MESSAGE && record.id === this.env.MUSE_PROBE_MESSAGE && record.to_device === "cf:remote-mcp" &&
              record.to_agent === "muse" && record.from_device === deviceId && record.from_agent === caller.agent_id &&
              deviceId.startsWith("ws:")) {
            const muse = this.env.REMOTE_MCP.get(this.env.REMOTE_MCP.idFromName("remote-mcp"));
            const response = await muse.fetch("https://device.internal/muse-readiness/" + record.id);
            const museVersion = response.ok ? await response.text() : null;
            Object.assign(result.result, { muse_readiness: { router: this.env.MUSE_READINESS_VERSION, muse: museVersion } });
          }
          if (trial && record && record.to_device === "cf:remote-mcp" && record.to_agent === "muse" &&
              record.from_device === deviceId && record.from_agent === caller.agent_id && await sha256(record.body) === trial) {
            const device = this.env.REMOTE_MCP.get(this.env.REMOTE_MCP.idFromName("remote-mcp"));
            const status = await device.fetch("https://device.internal/trial-status/" + record.id);
            if (status.ok) Object.assign(result.result, { muse_trial_evidence: await status.json() });
          }
        }
        send(ws, { type: "agent_result", call_id: frame.call_id, ...result } as RouterFrame);
        return;
      }

      case "ping":
        send(ws, { type: "pong" });
        return;
    }
  }

  override async webSocketClose(ws: WebSocket): Promise<void> {
    this.abandonToolCalls(ws);
    const attachment = readAttachment(ws);
    if (attachment) this.store.touchDevice(attachment.deviceId, new Date().toISOString());
    closeQuietly(ws, 1000, "closed");
  }

  override async webSocketError(ws: WebSocket): Promise<void> {
    this.abandonToolCalls(ws);
    closeQuietly(ws, 1011, "socket error");
  }

  // ------------------------------------------------------------- directory

  private openSockets(deviceId: string): WebSocket[] {
    return this.ctx.getWebSockets(deviceId).filter((socket) => socket.readyState === 1 /* OPEN */);
  }

  private async notifyStoredMuse(id: string, createdAt: string, body: string): Promise<void> {
    const trial = this.env.MUSE_GMAIL_TRIAL_SHA256;
    if (!trial || await sha256(body) !== trial) return;
    const device = this.env.REMOTE_MCP.get(this.env.REMOTE_MCP.idFromName("remote-mcp"));
    const result = await device.fetch("https://device.internal/muse-notice", {
      method: "POST", body: JSON.stringify({ id, createdAt }),
    });
    if (!result.ok) throw new Error("Muse notice refused");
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

  /**
   * Send one tool_call to the device's newest socket and wait for its answer.
   * Bounded three ways: the call's own timeout, the socket closing, and at most
   * MAX_TOOL_CALLS_PER_DEVICE calls waiting on one device.
   */
  private callTool(deviceId: string, request: ToolCallRequest): Promise<ToolCallOutcome> {
    const socket = newestSocket(this.openSockets(deviceId));
    if (!socket) return Promise.resolve({ kind: "offline" });
    let waiting = 0;
    for (const pending of this.pendingTools.values()) if (pending.deviceId === deviceId) waiting += 1;
    if (waiting >= MAX_TOOL_CALLS_PER_DEVICE) return Promise.resolve({ kind: "busy" });

    const callId = newToolCallId();
    return new Promise<ToolCallOutcome>((resolve) => {
      let timer: ReturnType<typeof setTimeout> | undefined;
      const finish = (outcome: ToolCallOutcome) => {
        if (!this.pendingTools.delete(callId)) return;
        if (timer !== undefined) clearTimeout(timer);
        resolve(outcome);
      };
      this.pendingTools.set(callId, { deviceId, socket, finish });
      timer = setTimeout(() => finish({ kind: "timeout" }), request.timeoutMs);
      try {
        socket.send(
          encodeFrame({
            type: "tool_call",
            call_id: callId,
            tool: request.tool,
            arguments: request.arguments,
            caller: request.caller,
            timeout_ms: request.timeoutMs,
            ...(request.requestId !== undefined ? { request_id: request.requestId } : {}),
          }),
        );
      } catch {
        finish({ kind: "offline" });
      }
    });
  }

  /** The socket a call went on is gone: its outcome is unknown. */
  private abandonToolCalls(ws: WebSocket): void {
    for (const pending of [...this.pendingTools.values()]) {
      if (pending.socket === ws) pending.finish({ kind: "disconnected" });
    }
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

/** The most recently opened socket of a device (a reconnect can overlap the old one). */
function newestSocket(sockets: readonly WebSocket[]): WebSocket | null {
  let best: WebSocket | null = null;
  let bestAt = "";
  for (const socket of sockets) {
    const connectedAt = readAttachment(socket)?.connectedAt ?? "";
    if (best === null || connectedAt > bestAt) {
      best = socket;
      bestAt = connectedAt;
    }
  }
  return best;
}

function newToolCallId(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return `tc_${Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("")}`;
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
