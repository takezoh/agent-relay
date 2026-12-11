/**
 * RemoteMcpDevice: shared transport for the MCP relay devices.
 *
 * To the router it is a device like the daemon: it holds one WebSocket to the
 * MessageRouter, declares its Agents with hello / agents_snapshot, and runs
 * every MCP tool call as an `agent_call`. It lives in the same Worker as the
 * router, as its own Durable Object class, and connects through the Durable
 * Object binding. Each device has its own object and router identity. Muse
 * retains the original object and `cf:remote-mcp/muse` address.
 *
 * The router owns inboxes. The device handles notification hints according to
 * its profile and persists delivery state locally.
 *
 * Ordering (design v6 §1.10, hole 5): a call records `last_call_at` before its
 * first await, and declaration frames are built from the registry at the moment
 * they are sent. On the one socket, frames keep their order, so the router
 * always sees an Agent declared before that Agent's call.
 */

import { DurableObject } from "cloudflare:workers";

import { handoffConfig } from "../handoff/http.js";
import { runHandoff, MCP_SUBJECT_HEADER } from "../handoff/mcp.js";
import { SUBJECT } from "../handoff/batch.js";
import { readSettings, type RelaySettings } from "../config.js";
import { DEVICE_HEADER, ROUTER_NAME } from "../router/durable-object.js";
import { callerWaitSeconds } from "../router/core/tools.js";
import { encodeFrame, isHandoffOp, parseRouterFrame, PROTOCOL_VERSION, type DeviceFrame, type RouterFrame } from "../wire.js";
import { declarationChanged, declaredAgents, nextExpiryAt, type AgentEntry } from "./core/agents.js";
import {
  handleJsonRpc,
  MCP_PROTOCOL_VERSION,
  parseJsonRpcBody,
  SERVER_INFO,
  type ToolResult,
} from "./core/jsonrpc.js";
import { isMcpAgentId } from "./core/path.js";
import { errorToolResult, okToolResult, toolOp, TOOLS, HANDOFF_TOOLS } from "./core/relay.js";
import { DotsEvents, DOTS_SCHEMA, sha256 } from "./dots.js";
import { museMail, MUSE_SCHEMA } from "./muse.js";

export const REMOTE_MCP_NAME = "remote-mcp";
export const REMOTE_MCP_DEVICE_ID = "cf:remote-mcp";
/** Set by the Worker entry: the Agent the request's path names. */
export const MCP_AGENT_HEADER = "x-relay-mcp-agent";
export const MCP_DEVICE_HEADER = "x-relay-mcp-device";
export const MCP_OWNER_HEADER = "x-relay-mcp-owner";
export const MAX_MCP_BODY_BYTES = 1024 * 1024;

const SCHEMA = [
  `CREATE TABLE IF NOT EXISTS mcp_agents (
     agent_id TEXT PRIMARY KEY,
     name TEXT NOT NULL,
     first_seen TEXT NOT NULL,
     last_call_at TEXT NOT NULL
   )`,
  `CREATE TABLE IF NOT EXISTS mcp_device (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1), name TEXT NOT NULL, owner TEXT NOT NULL
  )`,
  MUSE_SCHEMA,
  `CREATE TABLE IF NOT EXISTS muse_trial_evidence (id TEXT PRIMARY KEY, claimed INTEGER DEFAULT 0, gmail INTEGER DEFAULT 0, retrieved INTEGER DEFAULT 0)`,
  `CREATE TABLE IF NOT EXISTS muse_mail_trial (digest TEXT PRIMARY KEY, message_id TEXT NOT NULL)`,
  `CREATE TABLE IF NOT EXISTS muse_unread_pages (
    id TEXT PRIMARY KEY, pages INTEGER DEFAULT 0, unread_count INTEGER DEFAULT 0,
    next_hash TEXT DEFAULT '', terminal INTEGER DEFAULT 0, listed_at INTEGER, unread_only INTEGER
  )`,
  ...DOTS_SCHEMA,
];

interface PendingCall {
  resolve(frame: Extract<RouterFrame, { type: "agent_result" }> | null): void;
  timer: ReturnType<typeof setTimeout>;
}

export class RemoteMcpDevice extends DurableObject<Env> {
  private link: WebSocket | null = null;
  private connecting: Promise<WebSocket> | null = null;
  /** The Agent ids the router holds for this device (last hello or snapshot sent). */
  private sentDeclaration: string[] | null = null;
  private readonly pending = new Map<string, PendingCall>();
  private callSeq = 0;
  private deviceName = REMOTE_MCP_NAME;
  private dots: DotsEvents | undefined;
  private scanning: Promise<void> | undefined;
  private rescan = false;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const sql = ctx.storage.sql;
    ctx.blockConcurrencyWhile(async () => {
      for (const statement of SCHEMA) sql.exec(statement);
      const profile = sql.exec<{ name: string; owner: string }>("SELECT name, owner FROM mcp_device").toArray()[0];
      if (profile) this.setProfile(profile.name, profile.owner);
    });
  }

  private settings(): RelaySettings {
    return readSettings(this.env);
  }

  // ------------------------------------------------------------------- MCP

  override async fetch(request: Request): Promise<Response> {
    if (request.method === "GET" && request.url === "https://device.internal/muse-readiness/" + this.env.MUSE_PROBE_MESSAGE) {
      return new Response(this.env.MUSE_READINESS_VERSION);
    }
    if (request.method === "GET" && request.url.startsWith("https://device.internal/trial-status/msg_")) {
      const id = new URL(request.url).pathname.split("/").pop()!;
      const evidence = this.ctx.storage.sql.exec("SELECT claimed, gmail, retrieved, pages, unread_count, terminal, listed_at FROM muse_trial_evidence LEFT JOIN muse_unread_pages USING(id) WHERE id=?", id).toArray()[0];
      return Response.json(evidence ?? null);
    }
    if (request.method === "POST" && request.url === "https://device.internal/muse-notice") {
      const { id, createdAt } = await request.json<{ id: string; createdAt: string }>();
      this.ctx.storage.sql.exec("INSERT OR IGNORE INTO muse_trial_evidence (id) VALUES (?)", id);
      console.info("Muse stored notice received", id);
      return this.notifyStoredMessage(id, createdAt);
    }
    const agentId = request.headers.get(MCP_AGENT_HEADER) ?? "";
    if (!isMcpAgentId(agentId) || request.method !== "POST") {
      return json({ error: { code: "bad_request", message: "POST /mcp/<agent_id> through the Worker." } }, 400);
    }
    const body = await request.text();
    if (new TextEncoder().encode(body).length > MAX_MCP_BODY_BYTES) {
      return json({ error: { code: "body_too_large", message: "Max 1 MiB." } }, 413);
    }
    const name = request.headers.get(MCP_DEVICE_HEADER) ?? REMOTE_MCP_NAME;
    const owner = request.headers.get(MCP_OWNER_HEADER) ?? "";
    if (this.deviceName !== name && this.deviceName !== REMOTE_MCP_NAME) {
      return json({ error: { code: "bad_request", message: "Device identity mismatch." } }, 400);
    }
    if (name !== REMOTE_MCP_NAME && this.deviceName === REMOTE_MCP_NAME) {
      this.ctx.storage.sql.exec("INSERT INTO mcp_device (singleton, name, owner) VALUES (1, ?, ?)", name, owner);
      this.setProfile(name, owner);
    }

    // Every request counts as a call: record it before anything awaits.
    const now = new Date().toISOString();
    this.touchAgent(agentId, now);
    await this.scheduleAlarm(now);

    const parsed = parseJsonRpcBody(body);
    if (!parsed.ok) return json(parsed.response, 200, mcpHeaders());
    const dots = this.dots;
    const handoff = handoffConfig(this.env);
    const subject = request.headers.get(MCP_SUBJECT_HEADER);
    const response = await handleJsonRpc(parsed.message, {
      tools: handoff && subject && SUBJECT.test(subject) ? [...TOOLS, ...HANDOFF_TOOLS] : TOOLS,
      callTool: async (tool, args) => {
        if (!isHandoffOp(tool)) {
          if (agentId === "muse" && tool === "send_message" && this.env.MUSE_GMAIL_TRIAL_SHA256) {
            const trial = this.ctx.storage.sql.exec<{ message_id: string }>(
              "SELECT message_id FROM muse_mail_trial WHERE digest=?", this.env.MUSE_GMAIL_TRIAL_SHA256,
            ).toArray()[0];
            if (trial && (args.reply_to === trial.message_id || args.idempotency_key === "muse-reply-" + trial.message_id)) {
              const parent = await this.callTool(agentId, "get_message", { message_id: trial.message_id });
              const stored = parent.structured.message as { from?: string } | undefined;
              if (parent.isError || typeof stored?.from !== "string" || args.to !== stored.from ||
                  args.reply_to !== trial.message_id || args.idempotency_key !== "muse-reply-" + trial.message_id ||
                  (args.kind ?? "reply") !== "reply" || args.attachments !== undefined || args.subject !== undefined) {
                return errorToolResult({ code: "trial_reply_scope", message: "The trial permits one plain reply to its sender.", status: 403 });
              }
            }
          }
          const result = await this.callTool(agentId, tool, args);
          if (agentId === "muse" && tool === "get_message" && !result.isError) {
            if (typeof args.message_id === "string") this.ctx.storage.sql.exec("UPDATE muse_trial_evidence SET retrieved=1 WHERE id=?", args.message_id);
            if (typeof args.message_id === "string" && this.env.MUSE_GMAIL_TRIAL_SHA256) {
              this.ctx.storage.sql.exec("INSERT OR IGNORE INTO muse_unread_pages (id) SELECT message_id FROM muse_mail_trial WHERE digest=? AND message_id=?",
                this.env.MUSE_GMAIL_TRIAL_SHA256, args.message_id);
            }
            console.info("Muse external get_message succeeded", { message_id: args.message_id });
          }
          if (agentId === "muse" && tool === "list_messages" && !result.isError &&
              (args.box ?? "inbox") === "inbox" && args.conversation === undefined && this.env.MUSE_GMAIL_TRIAL_SHA256) {
            const page = result.structured;
            if (Array.isArray(page.messages) && (page.next_cursor === null || typeof page.next_cursor === "string")) {
              const previous = typeof args.cursor === "string" ? await sha256(args.cursor) : "";
              const next = typeof page.next_cursor === "string" ? await sha256(page.next_cursor) : "";
              const unread = page.messages.filter(message => message?.read === false).length;
              const mode = Number(args.unread_only === true);
              this.ctx.storage.sql.exec(
                `UPDATE muse_unread_pages SET pages=pages+1, unread_count=unread_count+?, next_hash=?, terminal=?, listed_at=?, unread_only=?
                 WHERE id=(SELECT message_id FROM muse_mail_trial WHERE digest=?) AND terminal=0 AND next_hash=? AND (unread_only IS NULL OR unread_only=?)`,
                unread, next, Number(page.next_cursor === null), Date.now(), mode, this.env.MUSE_GMAIL_TRIAL_SHA256, previous, mode);
            }
          }
          return result;
        }
        if (!handoff || !subject) {
          return errorToolResult({ code: "handoff_unavailable", message: "Handoff is unavailable for this caller.", status: 403 });
        }
        const result = await runHandoff(handoff, { kind: "remote", subject, device: name, agent: agentId }, tool, args);
        return result.ok ? okToolResult(result.result) : errorToolResult(result.error);
      },
      ...(dots ? { events: (method, params, id) => dots.handle(method, params, id) } : {}),
    });
    if (this.dots) await this.scheduleAlarm(new Date().toISOString());
    if (this.dots?.active) this.ctx.waitUntil(this.ensureLink().then(() => undefined).catch(() => undefined));
    if (response === null) return new Response(null, { status: 202, headers: mcpHeaders() });
    return json(response, 200, mcpHeaders());
  }

  private async notifyStoredMessage(id: string, createdAt: string): Promise<Response> {
    const cutoff = new Date(Date.now() - this.settings().retentionSeconds * 1000).toISOString();
    if (!/^msg_[0-9a-f]{12}$/.test(id) || !Number.isFinite(Date.parse(createdAt))) {
      return new Response(null, { status: 400 });
    }
    const mail = museMail(this.env);
    const trial = this.env.MUSE_GMAIL_TRIAL_SHA256;
    if (createdAt >= cutoff && mail && trial) {
      const sql = this.ctx.storage.sql;
      sql.exec("DELETE FROM muse_hints WHERE occurred < ?", cutoff);
      const claim = sql.exec("INSERT OR IGNORE INTO muse_hints (message_id, occurred) VALUES (?, ?)", id, createdAt);
      if (claim.rowsWritten && sql.exec(
        "INSERT OR IGNORE INTO muse_mail_trial (digest, message_id) VALUES (?, ?)", trial, id,
      ).rowsWritten) {
        // Keep the claim even if Gmail accepts the request but its response is lost.
        await this.ctx.storage.sync();
        try {
          sql.exec("UPDATE muse_trial_evidence SET claimed=1 WHERE id=?", id);
          console.info("Muse claim persisted", id);
          await mail(id);
          sql.exec("UPDATE muse_trial_evidence SET gmail=1 WHERE id=?", id);
          console.info("Muse Gmail accepted", id);
        } catch {
          return new Response(null, { status: 502 });
        }
      }
    }
    return new Response(null, { status: 204 });
  }

  private setProfile(name: string, owner: string): void {
    this.deviceName = name;
    if (name.startsWith("dots:")) this.dots = new DotsEvents(this.ctx.storage.sql, this.env, owner);
  }

  private async callTool(agentId: string, name: string, args: Record<string, unknown>): Promise<ToolResult> {
    const op = toolOp(name);
    if (!op) return errorToolResult({ code: "unknown_tool", message: `No tool named ${name}.`, status: 400 });

    let ws: WebSocket;
    try {
      ws = await this.ensureLink();
    } catch (error) {
      return errorToolResult({
        code: "router_unavailable",
        message: `The relay router is not reachable right now (${error instanceof Error ? error.message : "connect failed"}); retry with the same idempotency_key.`,
        status: 503,
      });
    }

    // Synchronous from here to the send: declare first if needed, then call.
    this.syncDeclaration(ws, new Date().toISOString());
    const callId = `m${(this.callSeq += 1).toString(36)}_${Date.now().toString(36)}`;
    const answer = new Promise<Extract<RouterFrame, { type: "agent_result" }> | null>((resolve) => {
      const timer = setTimeout(() => {
        this.pending.delete(callId);
        resolve(null);
      }, callerWaitSeconds(op, args, this.settings().mcpCallTimeoutSeconds) * 1000);
      this.pending.set(callId, { resolve, timer });
    });
    sendFrame(ws, { type: "agent_call", call_id: callId, agent_id: agentId, op, args });

    const result = await answer;
    if (!result) {
      return errorToolResult({
        code: "router_timeout",
        message: "The relay router did not answer in time; retry with the same idempotency_key.",
        status: 504,
      });
    }
    return result.ok ? okToolResult(result.result) : errorToolResult(result.error);
  }

  // -------------------------------------------------------------- registry

  private registry(): AgentEntry[] {
    return this.ctx.storage.sql
      .exec<{ agent_id: string; name: string; first_seen: string; last_call_at: string }>(
        `SELECT agent_id, name, first_seen, last_call_at FROM mcp_agents`,
      )
      .toArray();
  }

  /** First call registers the Agent (its name is its id); every call refreshes it. */
  private touchAgent(agentId: string, now: string): void {
    this.ctx.storage.sql.exec(
      `INSERT INTO mcp_agents (agent_id, name, first_seen, last_call_at) VALUES (?, ?, ?, ?)
       ON CONFLICT(agent_id) DO UPDATE SET last_call_at = excluded.last_call_at`,
      agentId,
      agentId,
      now,
      now,
    );
  }

  /** Send agents_snapshot when what the router holds differs from what should be declared. */
  private syncDeclaration(ws: WebSocket, now: string): void {
    const wanted = declaredAgents(this.registry(), now, this.settings().mcpAgentIdleSeconds);
    if (!declarationChanged(this.sentDeclaration, wanted)) return;
    sendFrame(ws, { type: "agents_snapshot", observed_at: now, agents: wanted, skipped_agents: 0 });
    this.sentDeclaration = wanted.map((agent) => agent.agent_id);
  }

  // ------------------------------------------------------------ router link

  private ensureLink(): Promise<WebSocket> {
    if (this.link && this.link.readyState === 1) return Promise.resolve(this.link);
    if (!this.connecting) {
      this.connecting = this.openLink().finally(() => {
        this.connecting = null;
      });
    }
    return this.connecting;
  }

  private async openLink(): Promise<WebSocket> {
    const namespace = this.env.RELAY_ROUTER;
    const stub = namespace.get(namespace.idFromName(ROUTER_NAME));
    const response = await stub.fetch("https://router.internal/ws", {
      headers: {
        upgrade: "websocket",
        [DEVICE_HEADER]: this.deviceName === REMOTE_MCP_NAME ? REMOTE_MCP_DEVICE_ID : `cf:${this.deviceName}`,
      },
    });
    const ws = response.webSocket;
    if (!ws) throw new Error(`router refused the device socket (HTTP ${response.status})`);
    ws.accept();
    ws.addEventListener("message", (event) => this.onFrame(ws, event.data));
    ws.addEventListener("close", () => this.onLinkClosed(ws));
    ws.addEventListener("error", () => this.onLinkClosed(ws));
    this.link = ws;

    const now = new Date().toISOString();
    const agents = declaredAgents(this.registry(), now, this.settings().mcpAgentIdleSeconds);
    sendFrame(ws, {
      type: "hello",
      protocol: PROTOCOL_VERSION,
      observed_at: now,
      device: {
        name: this.dots ? "Dots" : this.deviceName === "duet" ? "Duet" : "Remote MCP",
        platform: "cloudflare-workers",
        version: SERVER_INFO.version,
      },
      agents,
      skipped_agents: 0,
    });
    this.sentDeclaration = agents.map((agent) => agent.agent_id);
    return ws;
  }

  private onFrame(ws: WebSocket, data: unknown): void {
    const parsed = parseRouterFrame(typeof data === "string" ? data : "");
    if (!parsed.ok) return;
    const frame = parsed.frame;
    switch (frame.type) {
      case "agent_result": {
        const pending = this.pending.get(frame.call_id);
        if (!pending) return;
        this.pending.delete(frame.call_id);
        clearTimeout(pending.timer);
        pending.resolve(frame);
        return;
      }
      case "agents_refresh": {
        const now = new Date().toISOString();
        const agents = declaredAgents(this.registry(), now, this.settings().mcpAgentIdleSeconds);
        sendFrame(ws, { type: "agents_snapshot", observed_at: now, agents, skipped_agents: 0 });
        this.sentDeclaration = agents.map((agent) => agent.agent_id);
        return;
      }
      case "tool_call":
        // This device declares no tools, so the router should not send one; if it
        // does (a declaration just changed), the answer is unknown_tool.
        sendFrame(ws, {
          type: "tool_result",
          call_id: frame.call_id,
          ok: false,
          error: { code: "unknown_tool", message: "The Remote MCP device declares no tools." },
        });
        return;
      case "error":
        if (frame.code === "protocol_mismatch") this.onLinkClosed(ws);
        return;
      case "notify":
        if (frame.agent_id === "dots" && this.dots?.active) {
          this.ctx.waitUntil(this.scan(frame.agent_id));
        }
        return;
      case "welcome":
      case "pong":
        return;
    }
  }

  private scan(agentId: string): Promise<void> {
    this.rescan = true;
    if (!this.scanning) {
      this.scanning = (async () => {
        while (this.rescan) {
          this.rescan = false;
          await this.scanUnread(agentId);
        }
      })().catch(() => {
        // The next alarm or router resync can reread the inbox.
      }).finally(() => {
        this.scanning = undefined;
      });
    }
    return this.scanning;
  }

  private async scanUnread(agentId: string): Promise<void> {
    const dots = this.dots;
    if (!dots?.active) return;
    let cursor: string | null = null;
    do {
      const result = await this.callTool(agentId, "list_messages", { unread_only: true, limit: 100, cursor });
      if (result.isError || !Array.isArray(result.structured.messages)) return;
      for (const message of result.structured.messages) {
        if (typeof message?.message_id !== "string" || typeof message.created_at !== "string") continue;
        dots.enqueue(message.message_id, message.created_at);
      }
      cursor = typeof result.structured.next_cursor === "string" ? result.structured.next_cursor : null;
    } while (cursor);
    if (dots) await this.scheduleAlarm(new Date().toISOString());
  }

  private onLinkClosed(ws: WebSocket): void {
    if (this.link !== ws) return;
    this.link = null;
    this.sentDeclaration = null;
    for (const [callId, pending] of this.pending) {
      clearTimeout(pending.timer);
      pending.resolve(null);
      this.pending.delete(callId);
    }
  }

  // ------------------------------------------------------------------ alarm

  /**
   * Keepalive and the 7-day rule. While any Agent is declared, the alarm runs
   * at the keepalive interval (below the router's grace) or at the next expiry,
   * whichever comes first: it reconnects a dropped link and sends the new
   * declaration when an Agent's idle period has passed. With nothing declared
   * it withdraws the last Agent, closes the link and stops; the next MCP call
   * starts it again.
   */
  override async alarm(): Promise<void> {
    const now = new Date().toISOString();
    const settings = this.settings();
    if (this.dots?.active) this.touchAgent("dots", now);
    const declared = declaredAgents(this.registry(), now, settings.mcpAgentIdleSeconds);
    if (declared.length > 0) {
      try {
        const ws = await this.ensureLink();
        this.syncDeclaration(ws, new Date().toISOString());
        if (this.dots?.active) await this.scan("dots");
      } catch {
        // the next alarm retries
      }
    } else if (this.link) {
      const ws = this.link;
      this.syncDeclaration(ws, now);
      this.onLinkClosed(ws);
      try {
        ws.close(1000, "no agents declared");
      } catch {
        // already closed
      }
    }
    await this.dots?.drain(settings.retentionSeconds);
    await this.scheduleAlarm(now);
  }

  private async scheduleAlarm(now: string): Promise<void> {
    const settings = this.settings();
    const expiry = nextExpiryAt(this.registry(), now, settings.mcpAgentIdleSeconds);
    const dotsAlarm = this.dots?.nextAlarm ?? Infinity;
    if (expiry === null && dotsAlarm === Infinity) {
      await this.ctx.storage.deleteAlarm();
      return;
    }
    const keepalive = Date.parse(now) + settings.mcpKeepaliveSeconds * 1000;
    await this.ctx.storage.setAlarm(Math.min(keepalive, expiry === null ? Infinity : Date.parse(expiry), dotsAlarm));
  }
}

function sendFrame(ws: WebSocket, frame: DeviceFrame): void {
  try {
    ws.send(encodeFrame(frame));
  } catch {
    // a closed link is noticed by its close event
  }
}

function mcpHeaders(): Record<string, string> {
  return { "mcp-protocol-version": MCP_PROTOCOL_VERSION };
}

function json(body: Record<string, unknown>, status: number, extraHeaders: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8", ...extraHeaders },
  });
}

