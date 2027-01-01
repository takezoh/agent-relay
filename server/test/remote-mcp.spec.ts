/**
 * The Remote MCP device through the real Worker: an MCP client posts to
 * /<device>/mcp, the MCP host relays each tool call to the router as one
 * frame over the binding (no socket), and a daemon-like test device on
 * /device/ws is on the other side.
 */

import { env, reset, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  ORIGIN,
  TEST_CLIENT_ID,
  authHeaders,
  connectDevice,
  deviceIdFor,
  errorCode,
  okResult,
  routerStub,
  sayHello,
  type Frame,
  type OpenedSocket,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

const MUSE = "cf:remote-mcp/muse";
const LAPTOP = deviceIdFor(TEST_CLIENT_ID, "laptop");
const SEVEN_DAYS = 7 * 24 * 60 * 60;

let rpcId = 0;

async function mcpPost(path: string, message: Record<string, unknown>): Promise<{ status: number; body: Frame }> {
  const response = await SELF.fetch(`${ORIGIN}${path}`, {
    method: "POST",
    headers: { "content-type": "application/json", ...authHeaders() },
    body: JSON.stringify(message),
  });
  const text = await response.text();
  return { status: response.status, body: text === "" ? {} : (JSON.parse(text) as Frame) };
}

/** One MCP tool call as Muse; returns the MCP result (structuredContent, isError). */
async function museTool(name: string, args: Record<string, unknown> = {}, agent = "muse"): Promise<{ isError: boolean; structured: Frame }> {
  const response = await mcpPost(agent === "muse" ? "/muse/mcp" : `/mcp/${agent}`, {
    jsonrpc: "2.0",
    id: (rpcId += 1),
    method: "tools/call",
    params: { name, arguments: args },
  });
  expect(response.status, JSON.stringify(response.body)).toBe(200);
  const result = response.body.result as { isError: boolean; structuredContent: Frame };
  return { isError: result.isError, structured: result.structuredContent };
}

function remoteMcpStub(): DurableObjectStub {
  return env.REMOTE_MCP.get(env.REMOTE_MCP.idFromName("remote-mcp"));
}

async function withLaptop(run: (laptop: OpenedSocket) => Promise<void>): Promise<void> {
  const laptop = await connectDevice({ host: "laptop" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    await run(laptop);
  } finally {
    laptop.close();
    await laptop.closed;
  }
}

describe("MCP endpoint", () => {
  it("serves the Muse tools on /muse/mcp", async () => {
    const init = await mcpPost("/muse/mcp", { jsonrpc: "2.0", id: 1, method: "initialize" });
    expect(init.status).toBe(200);
    expect(init.body.result).toMatchObject({ serverInfo: { name: "agent-relay" } });
    const tools = await mcpPost("/muse/mcp", { jsonrpc: "2.0", id: 2, method: "tools/list" });
    const names = (tools.body.result as { tools: Array<{ name: string }> }).tools.map((tool) => tool.name).sort();
    expect(names).toEqual([
      "abort_transfer", "acknowledge", "begin_transfer", "call_device_tool", "complete_transfer",
      "get_device_tools", "get_message", "list_agents", "list_attachments", "list_devices", "list_messages",
      "mark_read", "send_message", "transfer_status",
    ].sort());
  });

  it("returns an agent-scoped upload URL and missing chunk indices through dedicated MCP", async () => {
    const begin = await museTool("begin_transfer",{name:"from-muse",size:1});
    expect(begin.isError).toBe(false);
    expect(begin.structured.upload).toMatchObject({url:expect.stringContaining("/cap/transfers/"),capability:expect.stringMatching(/^cap_/)});
    const id={transfer_id:begin.structured.transfer_id};
    const unfinished=await museTool("complete_transfer",id);
    expect(unfinished.structured.error).toMatchObject({code:"missing_chunks",missing_chunks:[0]});
    expect((await museTool("abort_transfer",id)).structured).toMatchObject({state:"aborted"});
  });

  it("retires the generic /mcp route", async () => {
    const bare = await mcpPost("/mcp", { jsonrpc: "2.0", id: 1, method: "initialize" });
    expect(bare.status).toBe(404);
    expect((bare.body.error as Frame).code).toBe("not_found");
  });
});

describe("Muse as an agent of the Remote MCP device", () => {
  it("is registered by its first call and lists itself and the daemon's agents", async () => {
    await withLaptop(async () => {
      const listed = await museTool("list_agents");
      expect(listed.isError).toBe(false);
      const agents = listed.structured.agents as Frame[];
      expect(agents.map((agent) => agent.agent).sort()).toEqual([MUSE, `${LAPTOP}/${BOT_DEVELOPER}`].sort());
      expect(agents.map((agent) => agent.device_id).sort()).toEqual(["cf:remote-mcp", LAPTOP].sort());
      expect(agents.some((agent) => "device" in agent)).toBe(false);
      expect(agents.find((agent) => agent.self)?.agent).toBe(MUSE);
    });
  });

  it("lists devices through list_devices, including a device that declares no Agents", async () => {
    const empty = await connectDevice({ host: "empty" });
    try {
      await sayHello(empty, []);
      const listed = await museTool("list_devices");
      expect(listed.isError, JSON.stringify(listed.structured)).toBe(false);
      const devices = listed.structured.devices as Frame[];
      expect(devices.map((device) => device.device_id)).toContain(deviceIdFor(TEST_CLIENT_ID, "empty"));
      expect(devices.some((device) => device.device_id === "cf:remote-mcp")).toBe(true);
      // A device entry carries no Agents and no tools.
      expect(devices.every((device) => !("agents" in device) && !("tools" in device) && !("agent_count" in device))).toBe(
        true,
      );
    } finally {
      empty.close();
      await empty.closed;
    }
  });

  it("sends to a daemon agent, which is notified, reads it and replies", async () => {
    await withLaptop(async (laptop) => {
      const sent = await museTool("send_message", { to: `${LAPTOP}/${BOT_DEVELOPER}`, body: "run the tests" });
      expect(sent.isError, JSON.stringify(sent.structured)).toBe(false);
      const message = sent.structured.message as Frame;
      expect(message).toMatchObject({
        from: { kind: "agent", device_id: "cf:remote-mcp", agent_id: "muse" },
        state: "delivered",
      });

      expect(await laptop.nextFrame((frame) => frame.type === "notify")).toEqual({
        type: "notify",
        agent_id: BOT_DEVELOPER,
      });
      const inbox = okResult(await laptop.call(BOT_DEVELOPER, "list_messages", { unread_only: true }));
      expect((inbox.messages as Frame[]).map((m) => m.body)).toEqual(["run the tests"]);
      okResult(await laptop.call(BOT_DEVELOPER, "acknowledge", { message_id: message.message_id }));
      okResult(
        await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "all green", reply_to: message.message_id }),
      );
    });
  });

  it("refuses an unknown tool and reports router errors as tool errors", async () => {
    await withLaptop(async () => {
      expect((await museTool("list_bots")).isError).toBe(true);
      const refused = await museTool("send_message", { to: "ws:nowhere/x", body: "hi" });
      expect(refused.isError).toBe(true);
      expect((refused.structured.error as Frame).code).toBe("device_unreachable");
    });
  });
});

describe("the 7-day rule", () => {
  it("withdraws an idle agent (unknown_agent) and declares it again on its next call", async () => {
    await withLaptop(async (laptop) => {
      await museTool("list_agents");
      await runInDurableObject(remoteMcpStub(), (_instance, state) => {
        const old = new Date(Date.now() - (SEVEN_DAYS * 1000 + 60_000)).toISOString();
        state.storage.sql.exec(`UPDATE mcp_agents SET last_call_at = ? WHERE agent_id = 'muse'`, old);
      });
      expect(await runDurableObjectAlarm(remoteMcpStub())).toBe(true);
      expect(errorCode(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "anyone?" }))).toBe(
        "unknown_agent",
      );

      expect((await museTool("list_agents")).isError).toBe(false);
      const welcome = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "welcome back" }));
      expect((welcome.message as Frame).body).toBe("welcome back");
    });
  });

  it("keeps an agent declared when its call lands just before the alarm (v6 §1.10, hole 5)", async () => {
    await withLaptop(async (laptop) => {
      await museTool("list_agents");
      await runInDurableObject(remoteMcpStub(), (_instance, state) => {
        const old = new Date(Date.now() - (SEVEN_DAYS * 1000 + 60_000)).toISOString();
        state.storage.sql.exec(`UPDATE mcp_agents SET last_call_at = ? WHERE agent_id = 'muse'`, old);
      });
      // The call refreshes last_call_at before the alarm runs.
      expect((await museTool("list_agents")).isError).toBe(false);
      await runDurableObjectAlarm(remoteMcpStub());
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "still here" }));
    });
  });
});

describe("router link", () => {
  function museDevice(devices: Frame[]): Frame | undefined {
    return devices.find((device) => device.device_id === "cf:remote-mcp");
  }

  it("declares its Agent on a request that never reaches the router", async () => {
    await withLaptop(async (laptop) => {
      expect((await mcpPost("/muse/mcp", { jsonrpc: "2.0", id: 1, method: "initialize" })).status).toBe(200);
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "right after initialize" }));
    });
  });

  it("keeps its check-in alarm when requests that never reach the router keep coming", async () => {
    expect((await museTool("list_agents")).isError).toBe(false);
    const alarmAt = () => runInDurableObject(remoteMcpStub(), (_instance, state) => state.storage.getAlarm());
    const first = await alarmAt();
    expect(first).not.toBeNull();
    await new Promise((resolve) => setTimeout(resolve, 20));
    await mcpPost("/muse/mcp", { jsonrpc: "2.0", id: 2, method: "tools/list" });
    expect(await alarmAt()).toBe(first);
  });

  it("declares itself again when the router forgot it, and the call still succeeds", async () => {
    await withLaptop(async (laptop) => {
      expect((await museTool("list_agents")).isError).toBe(false);
      const old = new Date(Date.now() - 601_000).toISOString();
      await runInDurableObject(routerStub(), (_instance, state) => {
        state.storage.sql.exec(`UPDATE relay_devices SET last_seen = ? WHERE device_id = 'cf:remote-mcp'`, old);
      });
      // Any frame sweeps the device past its grace.
      okResult(await laptop.call(BOT_DEVELOPER, "list_devices"));
      const listed = await museTool("list_agents");
      expect(listed.isError, JSON.stringify(listed.structured)).toBe(false);
      expect((listed.structured.agents as Frame[]).find((agent) => agent.self)?.agent).toBe(MUSE);
    });
  });

  it("holds no socket to the router and is listed as connected while it checks in", async () => {
    await withLaptop(async (laptop) => {
      expect((await museTool("list_agents")).isError).toBe(false);
      expect(await runInDurableObject(routerStub(), (_instance, state) => state.getWebSockets().length)).toBe(1);
      const listed = okResult(await laptop.call(BOT_DEVELOPER, "list_devices"));
      expect(museDevice(listed.devices as Frame[])).toMatchObject({ connected: true, stale: false, stale_reasons: [] });
    });
  });

  it("is gone once it stops checking in for longer than the grace, and back after its next alarm", async () => {
    await withLaptop(async (laptop) => {
      expect((await museTool("list_agents")).isError).toBe(false);
      const old = new Date(Date.now() - 601_000).toISOString();
      await runInDurableObject(routerStub(), (_instance, state) => {
        state.storage.sql.exec(`UPDATE relay_devices SET last_seen = ? WHERE device_id = 'cf:remote-mcp'`, old);
      });
      expect(errorCode(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "anyone?" }))).toBe(
        "device_unreachable",
      );
      expect(museDevice(okResult(await laptop.call(BOT_DEVELOPER, "list_devices")).devices as Frame[])).toBeUndefined();

      expect(await runDurableObjectAlarm(remoteMcpStub())).toBe(true);
      const back = museDevice(okResult(await laptop.call(BOT_DEVELOPER, "list_devices")).devices as Frame[]);
      expect(back).toMatchObject({ connected: true, stale_reasons: [] });
      expect(Date.parse(String(back?.last_seen))).toBeGreaterThan(Date.parse(old));
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "welcome back" }));
    });
  });
});
