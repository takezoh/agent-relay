/**
 * The Remote MCP device through the real Worker: an MCP client posts to
 * /mcp/<agent_id>, the RemoteMcpDevice relays each tool call to the router over
 * its own device socket, and a daemon-like test device on /device/ws is on the
 * other side.
 */

import { env, reset, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import toolsJson from "../../protocol/tools.json";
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
  it("serves initialize and the tools of protocol/tools.json on /mcp/<agent_id>", async () => {
    const init = await mcpPost("/muse/mcp", { jsonrpc: "2.0", id: 1, method: "initialize" });
    expect(init.status).toBe(200);
    expect(init.body.result).toMatchObject({ serverInfo: { name: "agent-relay" } });
    const tools = await mcpPost("/muse/mcp", { jsonrpc: "2.0", id: 2, method: "tools/list" });
    expect((tools.body.result as { tools: unknown }).tools).toEqual(toolsJson.filter(tool => tool.name !== "allocate_handoff" && tool.name !== "get_handoff_status"));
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

  it("names no agent on a bare /mcp", async () => {
    const bare = await mcpPost("/mcp", { jsonrpc: "2.0", id: 1, method: "initialize" });
    expect(bare.status).toBe(404);
    expect((bare.body.error as Frame).code).toBe("agent_required");
  });
});

describe("Muse as an agent of the Remote MCP device", () => {
  it("is registered by its first call and lists itself and the daemon's agents", async () => {
    await withLaptop(async () => {
      const listed = await museTool("list_agents");
      expect(listed.isError).toBe(false);
      const agents = listed.structured.agents as Frame[];
      expect(agents.map((agent) => agent.agent).sort()).toEqual([MUSE, `${LAPTOP}/${BOT_DEVELOPER}`].sort());
      expect(agents.find((agent) => agent.self)?.agent).toBe(MUSE);
    });
  });

  it("sends to a daemon agent, which is notified, reads it and replies; Muse pulls the reply", async () => {
    await withLaptop(async (laptop) => {
      const sent = await museTool("send_message", { to: `${LAPTOP}/${BOT_DEVELOPER}`, body: "run the tests" });
      expect(sent.isError, JSON.stringify(sent.structured)).toBe(false);
      const message = sent.structured.message as Frame;
      expect(message).toMatchObject({ from: MUSE, state: "delivered" });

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

      const read = await museTool("get_message", { message_id: message.message_id });
      expect(read.structured.message).toMatchObject({ state: "read" });
      const replies = await museTool("list_messages", { unread_only: true });
      expect((replies.structured.messages as Frame[]).map((m) => m.body)).toEqual(["all green"]);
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
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "welcome back" }));
      const inbox = await museTool("list_messages", { unread_only: true });
      expect((inbox.structured.messages as Frame[]).map((m) => m.body)).toEqual(["welcome back"]);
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
      expect((await museTool("list_messages")).isError).toBe(false);
      await runDurableObjectAlarm(remoteMcpStub());
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "still here" }));
    });
  });
});

describe("router link", () => {
  it("reconnects when the router closed its socket", async () => {
    await withLaptop(async () => {
      expect((await museTool("list_agents")).isError).toBe(false);
      await runInDurableObject(routerStub(), (_instance, state) => {
        for (const socket of state.getWebSockets("cf:remote-mcp")) socket.close(1001, "test");
      });
      // The next calls may race the close; the device reconnects on demand.
      let result = await museTool("list_agents");
      if (result.isError) result = await museTool("list_agents");
      expect(result.isError, JSON.stringify(result.structured)).toBe(false);
    });
  });
});
