/**
 * The Remote MCP device's pure parts: the 7-day declaration rule, the agent
 * path, and the MCP JSON-RPC surface over a fake tool caller.
 */

import { describe, expect, it } from "vitest";

import toolsJson from "../../protocol/tools.json";
import {
  declarationChanged,
  declaredAgents,
  isDeclared,
  nextExpiryAt,
  type AgentEntry,
} from "../src/remote-mcp/core/agents.js";
import { handleJsonRpc, parseJsonRpcBody, type ToolResult } from "../src/remote-mcp/core/jsonrpc.js";
import { resolveAgentPath } from "../src/remote-mcp/core/path.js";
import { TOOLS, errorToolResult, okToolResult, toolOp } from "../src/remote-mcp/core/relay.js";

const SEVEN_DAYS = 7 * 24 * 60 * 60;
const T0 = "2026-12-01T00:00:00.000Z";
const at = (ms: number): string => new Date(Date.parse(T0) + ms).toISOString();
const entry = (agent_id: string, lastCall: string, firstSeen = T0): AgentEntry => ({
  agent_id,
  name: agent_id,
  first_seen: firstSeen,
  last_call_at: lastCall,
});

describe("declaration (7 days, inclusive)", () => {
  it("declares an agent exactly 7 days after its last call and not one millisecond later", () => {
    expect(isDeclared(entry("muse", T0), at(SEVEN_DAYS * 1000), SEVEN_DAYS)).toBe(true);
    expect(isDeclared(entry("muse", T0), at(SEVEN_DAYS * 1000 + 1), SEVEN_DAYS)).toBe(false);
  });

  it("lists declared agents oldest first and finds the next expiry", () => {
    const entries = [entry("b", at(1000), at(500)), entry("a", T0, T0), entry("gone", at(-SEVEN_DAYS * 1000 - 5))];
    expect(declaredAgents(entries, at(2000), SEVEN_DAYS)).toEqual([
      { agent_id: "a", name: "a" },
      { agent_id: "b", name: "b" },
    ]);
    expect(nextExpiryAt(entries, at(2000), SEVEN_DAYS)).toBe(at(SEVEN_DAYS * 1000 + 1));
    expect(nextExpiryAt([], T0, SEVEN_DAYS)).toBeNull();
  });

  it("detects when the router holds a different declaration", () => {
    const wanted = [{ agent_id: "muse", name: "muse" }];
    expect(declarationChanged(null, wanted)).toBe(true);
    expect(declarationChanged(["muse"], wanted)).toBe(false);
    expect(declarationChanged([], wanted)).toBe(true);
    expect(declarationChanged(["muse"], [])).toBe(true);
  });
});

describe("agent path", () => {
  it("takes the agent from /mcp/<agent_id> and refuses a bare /mcp", () => {
    expect(resolveAgentPath("/mcp/e2e")).toEqual({ ok: true, agentId: "e2e" });
    expect(resolveAgentPath("/mcp")).toMatchObject({ ok: false, code: "agent_required" });
    expect(resolveAgentPath("/mcp/MUSE")).toMatchObject({ ok: false, code: "invalid_agent_path" });
  });
});

describe("MCP surface", () => {
  const calls: Array<[string, Record<string, unknown>]> = [];
  const handlers = {
    tools: TOOLS,
    async callTool(name: string, args: Record<string, unknown>): Promise<ToolResult> {
      calls.push([name, args]);
      return toolOp(name) ? okToolResult({ echoed: name }) : errorToolResult({ code: "unknown_tool", message: name, status: 400 });
    },
  };

  it("serves the tools of protocol/tools.json and relays tools/call", async () => {
    const list = await handleJsonRpc({ jsonrpc: "2.0", id: 1, method: "tools/list" }, handlers);
    expect((list?.result as { tools: unknown[] }).tools).toEqual(toolsJson.filter(tool => tool.name !== "allocate_handoff" && tool.name !== "get_handoff_status"));

    const call = await handleJsonRpc(
      { jsonrpc: "2.0", id: 2, method: "tools/call", params: { name: "list_agents", arguments: { x: 1 } } },
      handlers,
    );
    expect(call?.result).toMatchObject({ isError: false, structuredContent: { echoed: "list_agents" } });
    expect(calls.at(-1)).toEqual(["list_agents", { x: 1 }]);

    const unknown = await handleJsonRpc(
      { jsonrpc: "2.0", id: 3, method: "tools/call", params: { name: "list_bots" } },
      handlers,
    );
    expect(unknown?.result).toMatchObject({ isError: true });
  });

  it("answers initialize, ignores notifications and refuses batches", async () => {
    const init = await handleJsonRpc({ jsonrpc: "2.0", id: 1, method: "initialize" }, handlers);
    expect(init?.result).toMatchObject({ protocolVersion: "2025-06-18", serverInfo: { name: "agent-relay" } });
    expect(await handleJsonRpc({ jsonrpc: "2.0", method: "notifications/initialized" }, handlers)).toBeNull();
    expect(parseJsonRpcBody("[]")).toMatchObject({ ok: false });
  });
});
