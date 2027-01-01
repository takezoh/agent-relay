/**
 * get_device_tools and call_device_tool against fake ports: the in-memory store
 * and a recorded `callTool` hook in place of the Durable Object's socket.
 */

import { describe, expect, it } from "vitest";

import { runOp, type OpContext, type OpResult, type ToolCallOutcome, type ToolCallRequest } from "../src/router/app/ops.js";
import type { Op } from "../src/contract/frames.js";
import { MemoryStore } from "./fake-store.js";

const T0 = "2026-12-01T00:00:00.000Z";
const at = (ms: number): string => new Date(Date.parse(T0) + ms).toISOString();

const BOX = "ws:build-box";
const MCP = "cf:remote-mcp";
const MUSE = { kind: "agent", device_id: MCP, agent_id: "muse" } as const;
const STATUS = { name: "build_status", description: "CI result", inputSchema: { type: "object" }, "x-team": "ci" };

interface Harness {
  store: MemoryStore;
  now: string;
  connected: Set<string>;
  calls: { deviceId: string; request: ToolCallRequest }[];
  answer: ToolCallOutcome;
  principal: "human" | "machine";
  call(op: Op, args?: Record<string, unknown>): Promise<OpResult>;
}

function harness(): Harness {
  const h: Harness = {
    store: new MemoryStore(),
    now: T0,
    connected: new Set([BOX, MCP]),
    calls: [],
    answer: { kind: "result", result: { content: [{ type: "text", text: "green" }], isError: false } },
    principal: "human",
    async call(op, args = {}) {
      const ctx: OpContext = {
        store: h.store,
        caller: MUSE,
        principal: h.principal,
        now: h.now,
        settings: { deviceGraceSeconds: 600, retentionSeconds: 7 * 24 * 3600, agentsStaleSeconds: 900 },
        hasSocket: (deviceId) => h.connected.has(deviceId),
        refreshAgents: async () => ({ ok: true }),
        notify: () => undefined,
        newMessageId: () => "msg_000000000001",
        callTool: async (deviceId, request) => {
          h.calls.push({ deviceId, request });
          return h.answer;
        },
      };
      return runOp(op, args, ctx);
    },
  };
  h.store.upsertDevice({ device_id: BOX, name: "build-box", platform: "linux/amd64", connected_at: T0, last_seen: T0 });
  h.store.replaceAgents(BOX, [], T0);
  h.store.replaceDeviceTools(BOX, [STATUS], 1, T0);
  h.store.upsertDevice({ device_id: MCP, connected_at: T0, last_seen: T0 });
  h.store.replaceAgents(MCP, [{ agent_id: "muse", name: "muse" }], T0);
  return h;
}

function ok(outcome: OpResult): Record<string, unknown> {
  if (!outcome.ok) throw new Error(`expected ok, got ${JSON.stringify(outcome.error)}`);
  return outcome.result;
}

function refused(outcome: OpResult): { code: string; status: number } {
  if (outcome.ok) throw new Error(`expected an error, got ${JSON.stringify(outcome.result)}`);
  return { code: outcome.error.code, status: outcome.error.status };
}

describe("get_device_tools", () => {
  it("returns the device's list as declared, with the device and the skipped count", async () => {
    const h = harness();
    const got = ok(await h.call("get_device_tools", { device: BOX }));
    expect(got.tools).toEqual([STATUS]);
    expect(got.updated_at).toBe(T0);
    expect(got.skipped_tools).toBe(1);
    expect(got.device).toMatchObject({ device_id: BOX, name: "build-box", platform: "linux/amd64", connected: true, reachable_until: null });
  });

  it("shows the last list of a device that is offline but within the grace", async () => {
    const h = harness();
    h.connected.delete(BOX);
    h.now = at(600_000);
    const got = ok(await h.call("get_device_tools", { device: BOX }));
    expect(got.tools).toEqual([STATUS]);
    expect(got.device).toMatchObject({ connected: false, reachable_until: at(600_000) });
  });

  it("does not tell a device past the grace from one that never existed", async () => {
    const h = harness();
    h.connected.delete(BOX);
    h.now = at(600_001);
    expect(refused(await h.call("get_device_tools", { device: BOX }))).toEqual({ code: "device_unreachable", status: 404 });
    expect(refused(await h.call("get_device_tools", { device: "ws:nowhere" }))).toEqual({ code: "device_unreachable", status: 404 });
  });

  it("answers an empty list for a device that never declared tools", async () => {
    const h = harness();
    const got = ok(await h.call("get_device_tools", { device: MCP }));
    expect(got).toMatchObject({ tools: [], updated_at: null, skipped_tools: 0 });
  });

  it("refuses a malformed device id", async () => {
    const h = harness();
    expect(refused(await h.call("get_device_tools", { device: "has space" }))).toEqual({ code: "invalid_device", status: 400 });
    expect(refused(await h.call("get_device_tools", {}))).toEqual({ code: "invalid_device", status: 400 });
  });
});

describe("call_device_tool", () => {
  it("relays the call with the verified caller and returns the device's result", async () => {
    const h = harness();
    const got = ok(
      await h.call("call_device_tool", {
        device: BOX,
        tool: "build_status",
        arguments: { repo: "agent-relay" },
        timeout_seconds: 10,
        request_id: "r-1",
      }),
    );
    expect(got).toEqual({ device_id: BOX, tool: "build_status", result: h.answer.kind === "result" ? h.answer.result : null });
    expect(h.calls).toEqual([
      {
        deviceId: BOX,
        request: { tool: "build_status", arguments: { repo: "agent-relay" }, caller: "cf:remote-mcp/muse", timeoutMs: 10_000, requestId: "r-1" },
      },
    ]);
  });

  it("refuses without calling the device: unreachable, offline, unknown tool, bad arguments", async () => {
    const h = harness();
    expect(refused(await h.call("call_device_tool", { device: "ws:nowhere", tool: "build_status" }))).toEqual({
      code: "device_unreachable",
      status: 404,
    });
    expect(refused(await h.call("call_device_tool", { device: BOX, tool: "deploy" }))).toEqual({ code: "unknown_tool", status: 404 });
    expect(refused(await h.call("call_device_tool", { device: BOX, tool: "build_status", timeout_seconds: 0 }))).toEqual({
      code: "invalid_timeout",
      status: 400,
    });
    h.connected.delete(BOX);
    expect(refused(await h.call("call_device_tool", { device: BOX, tool: "build_status" }))).toEqual({
      code: "device_offline",
      status: 503,
    });
    expect(h.calls).toEqual([]);
  });

  it("calls a device that holds no socket but declared a target, until it stops checking in for longer than the grace", async () => {
    const h = harness();
    h.connected.delete(BOX);
    h.store.setDeviceTarget(BOX, { url: "https://box.example.com/tools", secret: "s".repeat(32) }, T0);
    h.now = at(600_000);
    const listed = ok(await h.call("get_device_tools", { device: BOX }));
    expect(listed.device).toMatchObject({ connected: true, reachable_until: at(600_000), stale_reasons: [] });
    ok(await h.call("call_device_tool", { device: BOX, tool: "build_status" }));
    expect(h.calls.map((call) => call.deviceId)).toEqual([BOX]);
    h.now = at(600_001);
    expect(refused(await h.call("call_device_tool", { device: BOX, tool: "build_status" }))).toEqual({
      code: "device_unreachable",
      status: 404,
    });
    expect(h.calls).toHaveLength(1);
  });

  it.each([
    [{ kind: "refused", error: { code: "forbidden", message: "not you" } }, "forbidden", 403],
    [{ kind: "refused", error: { code: "weird", message: "?" } }, "tool_failed", 502],
    [{ kind: "timeout" }, "tool_timeout", 504],
    [{ kind: "disconnected" }, "tool_outcome_unknown", 502],
    [{ kind: "busy" }, "device_busy", 503],
    [{ kind: "offline" }, "device_offline", 503],
    [{ kind: "result", result: { blob: "x".repeat(256 * 1024) } }, "result_too_large", 502],
  ] as [ToolCallOutcome, string, number][])("maps %j to %s", async (answer, code, status) => {
    const h = harness();
    h.answer = answer;
    expect(refused(await h.call("call_device_tool", { device: BOX, tool: "build_status" }))).toEqual({ code, status });
  });

  it("only lets a declared Agent call", async () => {
    const h = harness();
    h.store.replaceAgents(MCP, [], T0);
    expect(refused(await h.call("call_device_tool", { device: BOX, tool: "build_status" })).code).toBe("unknown_agent");
    expect(h.calls).toEqual([]);
  });
});

describe("requiresHuman", () => {
  const HUMAN_ONLY = { name: "dangerous", inputSchema: { type: "object" }, requiresHuman: true };

  it("refuses a machine caller without calling the device", async () => {
    const h = harness();
    h.store.replaceDeviceTools(BOX, [HUMAN_ONLY], 0, T0);
    h.principal = "machine";

    const outcome = await h.call("call_device_tool", { device: BOX, tool: "dangerous", arguments: {} });
    expect(outcome).toMatchObject({ ok: false, error: { code: "forbidden" } });
    expect(h.calls).toHaveLength(0);
  });

  it("lets a human caller run it", async () => {
    const h = harness();
    h.store.replaceDeviceTools(BOX, [HUMAN_ONLY], 0, T0);

    const outcome = await h.call("call_device_tool", { device: BOX, tool: "dangerous", arguments: {} });
    expect(outcome.ok).toBe(true);
    expect(h.calls).toHaveLength(1);
  });
});
