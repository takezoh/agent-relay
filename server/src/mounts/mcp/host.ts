/**
 * RemoteMcpDevice: shared transport for the MCP relay devices.
 *
 * To the router it is a device like the daemon, without a socket: it lives in
 * the same Worker, as its own Durable Object class, and hands the router one
 * frame at a time over the binding (`/inbound`), reading the router's frames
 * from the answer. It declares its Agents with hello / agents_snapshot and runs
 * every MCP tool call as a `call` from the Agent the path names. Each device has
 * its own object and router identity. Muse retains the original object and
 * `cf:remote-mcp/muse` address.
 *
 * Holding no connection is what lets the object sleep between requests. The
 * alarm's hello keeps the device within the router's grace and collects any
 * notify it missed; the router wakes the object with a notify (`NOTIFY_PATH`)
 * when a message arrives in between.
 *
 * The router owns inboxes. The device handles notification hints according to
 * its profile and persists delivery state locally.
 *
 * Ordering (design v6 §1.10, hole 5): a call records `last_call_at` before its
 * first await, and declaration frames are built from the registry at the moment
 * they are sent. Declarations go one at a time, and a call is sent only after
 * the declaration before it was answered, so the router always sees an Agent
 * declared before that Agent's call.
 */

import { DurableObject } from "cloudflare:workers";

import { handoffConfig } from "../../surfaces/handoff/http.js";
import { runHandoff, MCP_SUBJECT_HEADER } from "../../surfaces/handoff/mcp.js";
import { SUBJECT } from "../../shared/identity.js";
import type { DeviceContext, DeviceRuntime } from "./device.js";
import { readSettings, type RelaySettings } from "../../shared/settings.js";
import { DEVICE_HEADER, NOTIFY_PATH, OBJECT_HEADER, PRINCIPAL_HEADER, ROUTER_NAME } from "../../router/client.js";
import { callerWaitSeconds } from "../../contract/tools.js";
import { encodeFrame, isHandoffOp, PROTOCOL_VERSION, type CallError, type DeviceFrame, type Op, type RouterFrame } from "../../contract/frames.js";
import { declarationChanged, declaredAgents, nextExpiryAt, type AgentEntry } from "./agents.js";
import {
  handleJsonRpc,
  MCP_PROTOCOL_VERSION,
  parseJsonRpcBody,
  SERVER_INFO,
  type ToolResult,
} from "../../adapters/mcp/jsonrpc.js";
import { isAgentId } from "../../contract/agent.js";
import { errorToolResult, okToolResult, toolOp, TOOLS, HANDOFF_TOOLS } from "../../adapters/mcp/relay.js";
import { DOTS_SCHEMA } from "../../devices/dots/index.js";
import { descriptorFor, runtimeFor } from "../../devices/registry.js";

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
  ...DOTS_SCHEMA,
];

export class RemoteMcpDevice extends DurableObject<Env> {
  /**
   * The Agent ids the router holds for this device (last hello or snapshot it
   * answered). Null when unknown: this object just started, or a send failed.
   */
  private sentDeclaration: string[] | null = null;
  /** The declaration in flight; the next one waits for it. */
  private declaring: Promise<void> = Promise.resolve();
  private callSeq = 0;
  private deviceName = REMOTE_MCP_NAME;
  private runtime: DeviceRuntime | undefined;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const sql = ctx.storage.sql;
    ctx.blockConcurrencyWhile(async () => {
      for (const statement of SCHEMA) sql.exec(statement);
      const profile = sql.exec<{ name: string; owner: string }>("SELECT name, owner FROM mcp_device").toArray()[0];
      if (profile) this.setProfile(profile.name, profile.owner);
      if (!this.runtime) this.runtime = runtimeFor(this.deviceName, "", this.deviceContext());
    });
  }

  private settings(): RelaySettings {
    return readSettings(this.env);
  }

  // ------------------------------------------------------------------- MCP

  override async fetch(request: Request): Promise<Response> {
    if (new URL(request.url).pathname === NOTIFY_PATH) {
      this.onFrames([await request.json<RouterFrame>()]);
      return new Response(null, { status: 204 });
    }
    const agentId = request.headers.get(MCP_AGENT_HEADER) ?? "";
    if (!isAgentId(agentId) || request.method !== "POST") {
      return json({ error: { code: "bad_request", message: "POST /<device>/mcp through the Worker." } }, 400);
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
    if (!this.runtime) this.runtime = runtimeFor(this.deviceName, "", this.deviceContext());

    // Every request counts as a call: record it before anything awaits.
    const now = new Date().toISOString();
    this.touchAgent(agentId, now);
    await this.scheduleAlarm(now);

    const parsed = parseJsonRpcBody(body);
    if (!parsed.ok) return json(parsed.response, 200, mcpHeaders());
    const handoff = handoffConfig(this.env);
    const subject = request.headers.get(MCP_SUBJECT_HEADER);
    const response = await handleJsonRpc(parsed.message, {
      tools: [
        ...(this.runtime?.allowedOps
          ? TOOLS.filter((definition) => this.runtime!.allowedOps!.includes(definition.name))
          : TOOLS),
        ...(handoff && subject && SUBJECT.test(subject)
          ? (this.runtime?.allowedOps
            ? HANDOFF_TOOLS.filter((definition) => this.runtime!.allowedOps!.includes(definition.name))
            : HANDOFF_TOOLS)
          : []),
        ...(this.runtime?.tools(subject ?? undefined) ?? []),
      ],
      callTool: async (tool, args) => {
        if (!isHandoffOp(tool)) {
          const intercepted = await this.runtime?.beforeCall(agentId, tool, args);
          if (intercepted) return intercepted;
          const result = await this.callTool(agentId, tool, args);
          this.runtime?.afterCall(agentId, tool, args, result);
          return result;
        }
        if (!handoff || !subject) {
          return errorToolResult({ code: "handoff_unavailable", message: "Handoff is unavailable for this caller.", status: 403 });
        }
        const result = await runHandoff(handoff, { kind: "remote", subject, device: name, agent: agentId }, tool, args);
        return result.ok ? okToolResult(result.result) : errorToolResult(result.error);
      },
      ...(this.runtime?.events ? { events: this.runtime.events } : {}),
      ...(this.runtime?.instructions ? { instructions: this.runtime.instructions } : {}),
    });
    await this.runtime?.onRequest?.();
    // A request that never reached the router (initialize, events/subscribe)
    // still registered its Agent: declare it before answering.
    await this.declare().catch(() => undefined);
    if (response === null) return new Response(null, { status: 202, headers: mcpHeaders() });
    return json(response, 200, mcpHeaders());
  }

  private setProfile(name: string, owner: string): void {
    this.deviceName = name;
    this.runtime = runtimeFor(name, owner, this.deviceContext());
  }

  private deviceContext(): DeviceContext {
    return {
      env: this.env,
      sql: this.ctx.storage.sql,
      settings: () => this.settings(),
      call: (agentId, tool, args) => this.callTool(agentId, tool, args),
      wake: () => this.scheduleAlarm(new Date().toISOString()),
      waitUntil: (promise) => this.ctx.waitUntil(promise),
      touch: (agentId, now) => this.touchAgent(agentId, now),
    };
  }

  private async callTool(agentId: string, name: string, args: Record<string, unknown>): Promise<ToolResult> {
    const op = toolOp(name);
    if (!op) return errorToolResult({ code: "unknown_tool", message: `No tool named ${name}.`, status: 400 });
    let answer = await this.callRouter(agentId, op, args);
    // The router forgets a device it has not seen within the grace. The call
    // was refused before it ran, so declare again with hello and send it once more.
    if (!answer.ok && answer.error.code === "unknown_agent" && answer.error.status === 403) {
      this.sentDeclaration = null;
      answer = await this.callRouter(agentId, op, args);
    }
    return answer.ok ? okToolResult(answer.result) : errorToolResult(answer.error);
  }

  private async callRouter(
    agentId: string,
    op: Op,
    args: Record<string, unknown>,
  ): Promise<{ ok: true; result: Record<string, unknown> } | { ok: false; error: CallError }> {
    try {
      await this.declare();
    } catch (error) {
      return routerUnavailable(error);
    }
    const callId = `m${(this.callSeq += 1).toString(36)}_${Date.now().toString(36)}`;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timeout = new Promise<null>((resolve) => {
      timer = setTimeout(() => resolve(null), callerWaitSeconds(op, args, this.settings().mcpCallTimeoutSeconds) * 1000);
    });
    let frames: RouterFrame[] | null;
    try {
      frames = await Promise.race([
        this.send({ type: "call", call_id: callId, sender: { kind: "agent", agent_id: agentId }, op, args }),
        timeout,
      ]);
    } catch (error) {
      return routerUnavailable(error);
    } finally {
      clearTimeout(timer);
    }
    const result = frames?.find(
      (frame): frame is Extract<RouterFrame, { type: "call_result" }> =>
        frame.type === "call_result" && frame.call_id === callId,
    );
    if (result) return result.ok ? { ok: true, result: result.result } : { ok: false, error: result.error };
    return {
      ok: false,
      error: {
        code: "router_timeout",
        message: "The relay router did not answer in time; retry with the same idempotency_key.",
        status: 504,
      },
    };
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

  /**
   * Bring the router's copy of this device's Agents up to date. It says hello
   * when the router may hold nothing of this device (this object just started,
   * a send failed, or the last declaration was empty, after which the router may
   * have swept the device), or when `hello` asks for one (the keepalive);
   * otherwise it sends agents_snapshot, and only when the Agents changed.
   */
  private declare(hello = false): Promise<void> {
    const run = this.declaring.then(async () => {
      const now = new Date().toISOString();
      const agents = declaredAgents(this.registry(), now, this.settings().mcpAgentIdleSeconds);
      const sent = this.sentDeclaration;
      if (!hello && !declarationChanged(sent, agents)) return;
      this.sentDeclaration = null;
      const answer = await this.send(
        hello || sent === null || sent.length === 0
          ? {
            type: "hello",
            protocol: PROTOCOL_VERSION,
            observed_at: now,
            device: { ...(this.runtime?.descriptor ?? descriptorFor(this.deviceName)).info(), version: SERVER_INFO.version },
            agents,
            skipped_agents: 0,
          }
          : { type: "agents_snapshot", observed_at: now, agents, skipped_agents: 0 },
      );
      const refused = answer.find((frame) => frame.type === "error");
      if (refused) throw new Error(`router refused the declaration (${refused.code})`);
      this.sentDeclaration = agents.map((agent) => agent.agent_id);
    });
    this.declaring = run.catch(() => undefined);
    return run;
  }

  // ------------------------------------------------------------ router link

  /** One frame to the router; its answer frames are handled, and returned. */
  private async send(frame: DeviceFrame): Promise<RouterFrame[]> {
    const namespace = this.env.RELAY_ROUTER;
    const stub = namespace.get(namespace.idFromName(ROUTER_NAME));
    const response = await stub.fetch("https://router.internal/inbound", {
      method: "POST",
      headers: {
        "content-type": "application/json",
        [DEVICE_HEADER]: this.deviceName === REMOTE_MCP_NAME ? REMOTE_MCP_DEVICE_ID : `cf:${this.deviceName}`,
        [PRINCIPAL_HEADER]: "human",
        [OBJECT_HEADER]: this.deviceName,
      },
      body: encodeFrame(frame),
    });
    if (!response.ok) {
      await response.body?.cancel();
      throw new Error(`router refused the frame (HTTP ${response.status})`);
    }
    const { frames } = await response.json<{ frames: RouterFrame[] }>();
    this.onFrames(frames);
    return frames;
  }

  /** The router's notify hints, from an answer or from a wake-up. */
  private onFrames(frames: readonly RouterFrame[]): void {
    for (const frame of frames) {
      if (frame.type === "notify") this.runtime?.onNotify?.(frame.agent_id);
    }
  }

  // ------------------------------------------------------------------ alarm

  /**
   * Keepalive and the 7-day rule. While any Agent is declared, the alarm runs
   * at the keepalive interval (below the router's grace) or at the next expiry,
   * whichever comes first, and says hello: the router sees the device again,
   * takes the current declaration and resends any notify it missed. With
   * nothing declared it withdraws the last Agent and stops; the next MCP call
   * starts it again.
   */
  override async alarm(): Promise<void> {
    const now = new Date().toISOString();
    const settings = this.settings();
    await this.runtime?.onAlarm?.(now);
    const declared = declaredAgents(this.registry(), now, settings.mcpAgentIdleSeconds);
    try {
      await this.declare(declared.length > 0);
    } catch {
      // the next alarm retries
    }
    await this.runtime?.drain?.(settings.retentionSeconds);
    await this.scheduleAlarm(now);
  }

  private async scheduleAlarm(now: string): Promise<void> {
    const settings = this.settings();
    const expiry = nextExpiryAt(this.registry(), now, settings.mcpAgentIdleSeconds);
    const dotsAlarm = this.runtime?.nextAlarm?.() ?? Infinity;
    if (expiry === null && dotsAlarm === Infinity) {
      await this.ctx.storage.deleteAlarm();
      return;
    }
    const keepalive = Date.parse(now) + settings.mcpKeepaliveSeconds * 1000;
    const next = Math.min(keepalive, expiry === null ? Infinity : Date.parse(expiry), dotsAlarm);
    // Never postpone a pending alarm: requests that do not reach the router
    // would otherwise hold off the check-in until the router forgets the device.
    const pending = await this.ctx.storage.getAlarm();
    await this.ctx.storage.setAlarm(pending !== null && pending > Date.now() && pending < next ? pending : next);
  }
}

function routerUnavailable(error: unknown): { ok: false; error: CallError } {
  return {
    ok: false,
    error: {
      code: "router_unavailable",
      message: `The relay router is not reachable right now (${error instanceof Error ? error.message : "send failed"}); retry with the same idempotency_key.`,
      status: 503,
    },
  };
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

