/**
 * RemoteMcpDevice: the device that carries MCP clients (Muse) as Agents.
 *
 * To the router it is a device like the daemon: it holds one WebSocket to the
 * MessageRouter, declares its Agents with hello / agents_snapshot, and runs
 * every MCP tool call as an `agent_call`. It lives in the same Worker as the
 * router, as its own Durable Object class, and connects through the Durable
 * Object binding; its device id (`cf:remote-mcp`) is set by this code.
 *
 * MCP clients only pull (list_messages, acknowledge), so `notify` frames are
 * ignored. The device keeps no messages: the inbox is the router's.
 *
 * Ordering (design v6 §1.10, hole 5): a call records `last_call_at` before its
 * first await, and declaration frames are built from the registry at the moment
 * they are sent. On the one socket, frames keep their order, so the router
 * always sees an Agent declared before that Agent's call.
 */

import { DurableObject } from "cloudflare:workers";

import { readSettings, type RelaySettings } from "../config.js";
import { DEVICE_HEADER, ROUTER_NAME } from "../router/durable-object.js";
import { callerWaitSeconds } from "../router/core/tools.js";
import { encodeFrame, parseRouterFrame, PROTOCOL_VERSION, type DeviceFrame, type RouterFrame } from "../wire.js";
import { declarationChanged, declaredAgents, nextExpiryAt, type AgentEntry } from "./core/agents.js";
import {
  handleJsonRpc,
  MCP_PROTOCOL_VERSION,
  parseJsonRpcBody,
  SERVER_INFO,
  type ToolResult,
} from "./core/jsonrpc.js";
import { isMcpAgentId } from "./core/path.js";
import { errorToolResult, okToolResult, toolOp, TOOLS } from "./core/relay.js";

export const REMOTE_MCP_NAME = "remote-mcp";
export const REMOTE_MCP_DEVICE_ID = "cf:remote-mcp";
/** Set by the Worker entry: the Agent the request's path names. */
export const MCP_AGENT_HEADER = "x-relay-mcp-agent";
export const MAX_MCP_BODY_BYTES = 1024 * 1024;

const SCHEMA = [
  `CREATE TABLE IF NOT EXISTS mcp_agents (
     agent_id TEXT PRIMARY KEY,
     name TEXT NOT NULL,
     first_seen TEXT NOT NULL,
     last_call_at TEXT NOT NULL
   )`,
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

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const sql = ctx.storage.sql;
    ctx.blockConcurrencyWhile(async () => {
      for (const statement of SCHEMA) sql.exec(statement);
    });
  }

  private settings(): RelaySettings {
    return readSettings(this.env);
  }

  // ------------------------------------------------------------------- MCP

  override async fetch(request: Request): Promise<Response> {
    const agentId = request.headers.get(MCP_AGENT_HEADER) ?? "";
    if (!isMcpAgentId(agentId) || request.method !== "POST") {
      return json({ error: { code: "bad_request", message: "POST /mcp/<agent_id> through the Worker." } }, 400);
    }
    const body = await request.text();
    if (new TextEncoder().encode(body).length > MAX_MCP_BODY_BYTES) {
      return json({ error: { code: "body_too_large", message: "Max 1 MiB." } }, 413);
    }

    // Every request counts as a call: record it before anything awaits.
    const now = new Date().toISOString();
    this.touchAgent(agentId, now);
    await this.scheduleAlarm(now);

    const parsed = parseJsonRpcBody(body);
    if (!parsed.ok) return json(parsed.response, 200, mcpHeaders());
    const response = await handleJsonRpc(parsed.message, {
      tools: TOOLS,
      callTool: (name, args) => this.callTool(agentId, name, args),
    });
    if (response === null) return new Response(null, { status: 202, headers: mcpHeaders() });
    return json(response, 200, mcpHeaders());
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
      headers: { upgrade: "websocket", [DEVICE_HEADER]: REMOTE_MCP_DEVICE_ID },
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
      device: { name: "Remote MCP", platform: "cloudflare-workers", version: SERVER_INFO.version },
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
      // MCP clients pull their inbox: a new-mail hint needs no action here.
      case "notify":
      case "welcome":
      case "pong":
        return;
    }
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
    const declared = declaredAgents(this.registry(), now, settings.mcpAgentIdleSeconds);
    if (declared.length > 0) {
      try {
        const ws = await this.ensureLink();
        this.syncDeclaration(ws, new Date().toISOString());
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
    await this.scheduleAlarm(now);
  }

  private async scheduleAlarm(now: string): Promise<void> {
    const settings = this.settings();
    const expiry = nextExpiryAt(this.registry(), now, settings.mcpAgentIdleSeconds);
    if (expiry === null) {
      await this.ctx.storage.deleteAlarm();
      return;
    }
    const keepalive = Date.parse(now) + settings.mcpKeepaliveSeconds * 1000;
    await this.ctx.storage.setAlarm(Math.min(keepalive, Date.parse(expiry)));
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

