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
import { TransferError } from "../domain/transfers.js";
import { DurableObject } from "cloudflare:workers";

import { readSettings, type RelaySettings } from "../../shared/settings.js";
import {
  encodeFrame,
  parseDeviceFrame,
  PROTOCOL_VERSION,
  type DeviceFrame,
  type RouterFrame,
} from "../../contract/frames.js";
import type { ToolCallOutcome, ToolCallRequest } from "../app/ops.js";
import { handleFrame, type FrameHost } from "../app/frames.js";
import { agentOf, isDeviceId, senderFor } from "../../contract/agent.js";
import { DEVICE_HEADER, NOTIFY_PATH, OBJECT_HEADER, principalFrom, type Principal } from "../client.js";
import { extensionFor } from "../extensions.js";
import { clampObservedAt, unreachableDeviceIds, type RefreshOutcome } from "../domain/directory.js";
import { newMessageId, retentionCutoff } from "../domain/messaging.js";
import { resyncTargets } from "../domain/notify.js";
import { MAX_TOOL_CALLS_PER_DEVICE } from "../../contract/tools.js";
import { createSqlStore, resetLegacyStore, SCHEMA } from "./store.js";
import type { DeviceTarget, StorePort } from "../ports/store.js";

/** Set by the trusted caller (Worker entry or Remote MCP device): the device id. */
/** How many expired messages one frame deletes at most. */
export const RETENTION_SWEEP_LIMIT = 200;
/** What a device may choose as the secret for its delivery target. */
const TARGET_SECRET = /^[\x21-\x7e]{32,256}$/;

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
  /** Who the edge said the credential was: human or machine. */
  principal: Principal;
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
      // Protocol v1 changed the message and transfer shape: a store written by
      // the older contract is dropped here, once (store.ts).
      resetLegacyStore(sql);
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
    if (url.pathname === "/inbound") return this.deliver(request);
    if (url.pathname === "/tools" && (request.method === "PUT" || request.method === "DELETE")) {
      return this.declareTools(request);
    }
    return json({ error: { code: "not_found", message: `No op ${url.pathname}.` } }, 404);
  }

  /**
   * One frame handed in over HTTP instead of a socket. The transport decided the
   * shape; this decides what it means, with the same handler as a socket frame.
   */
  /**
   * Where a tool call goes when this device holds no socket, and which tools it
   * has. The transport declared the URL; this stores it and answers nothing else.
   */
  private async declareTools(request: Request): Promise<Response> {
    const deviceId = request.headers.get(DEVICE_HEADER) ?? "";
    if (!isDeviceId(deviceId)) {
      return json({ error: { code: "missing_device", message: "No verified device." } }, 400);
    }
    const now = new Date().toISOString();
    if (request.method === "DELETE") {
      this.store.clearDeviceTarget(deviceId);
      return json({ ok: true }, 200);
    }
    const body = (await request.json().catch(() => null)) as
      | { url?: unknown; secret?: unknown; tools?: unknown }
      | null;
    const url = typeof body?.url === "string" ? body.url.trim() : "";
    let parsed: URL;
    try {
      parsed = new URL(url);
    } catch {
      return json({ error: { code: "invalid_url", message: "url must be an absolute https URL." } }, 400);
    }
    if (parsed.protocol !== "https:" || parsed.username !== "" || parsed.password !== "" || url.length > 512) {
      return json({ error: { code: "invalid_url", message: "url must be an absolute https URL." } }, 400);
    }
    const secret = typeof body?.secret === "string" ? body.secret : "";
    if (!TARGET_SECRET.test(secret)) {
      return json(
        { error: { code: "invalid_secret", message: "secret must be 32-256 printable ASCII characters without spaces." } },
        400,
      );
    }
    // A device reached only over HTTP still exists: register it so directory
    // entries, reachability and tool lists have a row to hang from.
    this.store.upsertDevice({ device_id: deviceId, connected_at: now, last_seen: now });
    this.store.setDeviceTarget(deviceId, { url, secret }, now);
    // Over HTTP a device can declare no Agents (only a call is delivered), so
    // without a socket its Agent list is empty as of now, not unknown.
    if (this.openSockets(deviceId).length === 0) this.store.replaceAgents(deviceId, [], now);
    if (Array.isArray(body?.tools)) {
      this.store.replaceDeviceTools(deviceId, body.tools as never, 0, now);
    }
    return json({ ok: true }, 200);
  }

  /** One tool call over HTTP: the device answers in the response, or it is unknown. */
  private async callToolOverHttp(target: DeviceTarget, request: ToolCallRequest): Promise<ToolCallOutcome> {
    const response = await fetch(target.url, {
      method: "POST",
      redirect: "manual",
      headers: { "content-type": "application/json", authorization: `Bearer ${target.secret}` },
      body: JSON.stringify({
        type: "tool_call",
        call_id: newToolCallId(),
        tool: request.tool,
        arguments: request.arguments,
        caller: request.caller,
        timeout_ms: request.timeoutMs,
        ...(request.requestId !== undefined ? { request_id: request.requestId } : {}),
      }),
      signal: AbortSignal.timeout(request.timeoutMs),
    }).catch(() => undefined);
    if (response === undefined) return { kind: "offline" };
    if (!response.ok) {
      await response.body?.cancel().catch(() => undefined);
      return { kind: "offline" };
    }
    const body = (await response.json().catch(() => undefined)) as
      | { ok?: unknown; result?: unknown; error?: { code?: unknown; message?: unknown } }
      | undefined;
    if (body?.ok === true && typeof body.result === "object" && body.result !== null) {
      return { kind: "result", result: body.result as Record<string, unknown> };
    }
    if (body?.ok === false && body.error !== undefined) {
      const code = typeof body.error.code === "string" ? body.error.code : "refused";
      const message = typeof body.error.message === "string" ? body.error.message : "The device refused.";
      return { kind: "refused", error: { code, message } };
    }
    return { kind: "offline" };
  }

  private async deliver(request: Request): Promise<Response> {
    const deviceId = request.headers.get(DEVICE_HEADER) ?? "";
    if (!isDeviceId(deviceId)) {
      return json({ error: { code: "missing_device", message: "No verified device." } }, 400);
    }
    const parsed = parseDeviceFrame(await request.text());
    if (!parsed.ok) {
      return json({ error: { code: parsed.code, message: parsed.message } }, 400);
    }
    const now = new Date().toISOString();
    const settings = this.settings();
    this.store.touchDevice(deviceId, now);
    const object = request.headers.get(OBJECT_HEADER);
    if (object) this.store.setDeviceObject(deviceId, object, now);
    this.maintain(now, settings);
    const frames: RouterFrame[] = [];
    await handleFrame(
      this.frameHost(),
      { id: deviceId, principal: principalFrom(request.headers), connectedAt: now },
      parsed.frame,
      now,
      settings,
      {
        send: (frame) => frames.push(frame),
        close: () => undefined,
        greeted: () => undefined,
      },
    );
    return json({ frames }, 200);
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
    const attachment: SocketAttachment = { deviceId, principal: principalFrom(request.headers), connectedAt: now, greeted: false };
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
    await handleFrame(
      this.frameHost(),
      { id: attachment.deviceId, principal: attachment.principal, connectedAt: attachment.connectedAt },
      frame,
      now,
      settings,
      {
        send: (reply) => send(ws, reply),
        close: (code, reason) => closeQuietly(ws, code, reason),
        greeted: () =>
          ws.serializeAttachment({ ...attachment, greeted: true } satisfies SocketAttachment),
      },
    );
  }

  /** What the frame handler may touch. Nothing here knows about sockets. */
  private frameHost(): FrameHost {
    return {
      store: this.store,
      transfers: this.transfers,
      env: this.env,
      pendingTools: this.pendingTools,
      openSockets: (deviceId) => this.openSockets(deviceId),
      requestRefresh: (deviceId, settings) => this.requestRefresh(deviceId, settings),
      resolveRefresh: (deviceId, outcome) => this.resolveRefresh(deviceId, outcome),
      notify: (deviceId, agentId) => this.notify(deviceId, agentId),
      callTool: (deviceId, request) => this.callTool(deviceId, request),
    };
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

  /**
   * The device's open sockets. `getWebSockets(tag)` matches tags by prefix, so a
   * device `ws:c` would also receive the frames of `ws:c:host`; the attachment
   * names the device exactly and is what decides here.
   */
  private openSockets(deviceId: string): WebSocket[] {
    return this.ctx
      .getWebSockets()
      .filter((socket) => socket.readyState === 1 && readAttachment(socket)?.deviceId === deviceId);
  }

  /**
   * Fire-and-forget: a lost notify is made good by the resync on hello. A device
   * without a socket that is an object of this Worker is woken with the same
   * frame; any other device has nothing to hear it with.
   */
  private notify(deviceId: string, agentId: string): void {
    const payload = encodeFrame({ type: "notify", agent_id: agentId });
    const sockets = this.openSockets(deviceId);
    for (const socket of sockets) {
      try {
        socket.send(payload);
      } catch {
        // the socket is going away; its reconnect resyncs
      }
    }
    const object = sockets.length === 0 ? this.store.deviceObject(deviceId) : undefined;
    if (object === undefined) return;
    const stub = this.env.REMOTE_MCP.get(this.env.REMOTE_MCP.idFromName(object));
    this.ctx.waitUntil(
      stub
        .fetch(`https://device.internal${NOTIFY_PATH}`, { method: "POST", body: payload })
        .then((response) => response.body?.cancel())
        .catch(() => undefined),
    );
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
        // Record it, so a later list_devices reports the device as stale.
        this.store.setAgentsRefreshError(deviceId, `refresh_timeout: no agents_snapshot within ${limit}s`);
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
    // A device that declared a delivery target answers without holding a socket;
    // a device that declared none is offline exactly as before.
    if (!socket) {
      const target = this.store.deviceTarget(deviceId);
      console.log('callTool probe', deviceId, target === undefined ? 'no-target' : 'target');
      if (target === undefined) return Promise.resolve({ kind: "offline" });
      return this.callToolOverHttp(target, request);
    }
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
      principal: attachment.principal === "human" ? "human" : "machine",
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
