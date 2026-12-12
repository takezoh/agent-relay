/**
 * Device tools through the real Worker and Durable Objects. A test device on
 * /device/ws declares tools in its hello and answers tool_call frames by hand;
 * other devices (and an MCP client through the Remote MCP device) call them.
 */

import { reset, runInDurableObject, SELF } from "cloudflare:test";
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

const LAPTOP = deviceIdFor(TEST_CLIENT_ID, "laptop");
const BOX = deviceIdFor(TEST_CLIENT_ID, "build-box");
const STATUS = {
  name: "build_status",
  description: "The latest CI result of a repository.",
  inputSchema: { type: "object", properties: { repo: { type: "string" } } },
  "x-team": "ci",
};
const DEPLOY = { name: "deploy", inputSchema: { type: "object" } };

/** A device that offers tools: it declares them in hello and has no Agents. */
async function toolDevice(tools: Frame[] = [STATUS]): Promise<OpenedSocket> {
  const box = await connectDevice({ host: "build-box" });
  const before = box.frames.length;
  box.answerRefreshWith([]);
  box.send({
    type: "hello",
    protocol: 1,
    observed_at: new Date().toISOString(),
    device: { name: "build-box", platform: "linux/amd64", version: "test" },
    agents: [],
    tools,
  });
  await box.nextFrame((frame) => frame.type === "welcome" && box.frames.indexOf(frame) >= before);
  return box;
}

async function withDevices(run: (laptop: OpenedSocket, box: OpenedSocket) => Promise<void>): Promise<void> {
  const laptop = await connectDevice({ host: "laptop" });
  const box = await toolDevice();
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    await run(laptop, box);
  } finally {
    for (const device of [laptop, box]) {
      device.close();
      await device.closed;
    }
  }
}

const isToolCall = (frame: Frame) => frame.type === "tool_call";

describe("get_device_tools", () => {
  it("returns the declared list as the device wrote it, and tools_snapshot replaces it", async () => {
    await withDevices(async (laptop, box) => {
      const listed = okResult(await laptop.call(BOT_DEVELOPER, "get_device_tools", { device: BOX }));
      expect(listed.tools).toEqual([STATUS]);
      expect(listed.skipped_tools).toBe(0);
      expect(listed.device).toMatchObject({ device_id: BOX, name: "build-box", connected: true });

      box.send({ type: "tools_snapshot", tools: [DEPLOY, { name: "bad name", inputSchema: {} }, STATUS, DEPLOY] });
      await expect
        .poll(async () => okResult(await laptop.call(BOT_DEVELOPER, "get_device_tools", { device: BOX })).tools)
        .toEqual([STATUS]);
      const after = okResult(await laptop.call(BOT_DEVELOPER, "get_device_tools", { device: BOX }));
      expect(after.skipped_tools).toBe(3);
    });
  });

  it("lists nothing for a device whose hello declared no tools", async () => {
    await withDevices(async (laptop) => {
      const own = okResult(await laptop.call(BOT_DEVELOPER, "get_device_tools", { device: LAPTOP }));
      expect(own.tools).toEqual([]);
      expect(errorCode(await laptop.call(BOT_DEVELOPER, "get_device_tools", { device: "ws:nowhere" }))).toBe("device_unreachable");
    });
  });
});

describe("call_device_tool", () => {
  it("relays the call to the device with the verified caller and returns its result", async () => {
    await withDevices(async (laptop, box) => {
      const answer = laptop.call(BOT_DEVELOPER, "call_device_tool", {
        device: BOX,
        tool: "build_status",
        arguments: { repo: "agent-relay" },
        request_id: "r-1",
      });
      const call = await box.nextFrame(isToolCall);
      expect(call).toMatchObject({
        type: "tool_call",
        tool: "build_status",
        arguments: { repo: "agent-relay" },
        caller: `${LAPTOP}/${BOT_DEVELOPER}`,
        timeout_ms: 30_000,
        request_id: "r-1",
      });
      expect(String(call.call_id)).toMatch(/^tc_[0-9a-f]{32}$/);
      const result = { content: [{ type: "text", text: "green" }], structuredContent: { status: "green" }, isError: false };
      box.send({ type: "tool_result", call_id: call.call_id, ok: true, result });
      expect(okResult(await answer)).toEqual({ device_id: BOX, tool: "build_status", result });
    });
  });

  it("passes a device's refusal through", async () => {
    await withDevices(async (laptop, box) => {
      const answer = laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status" });
      const call = await box.nextFrame(isToolCall);
      box.send({ type: "tool_result", call_id: call.call_id, ok: false, error: { code: "forbidden", message: "not for you" } });
      const failed = await answer;
      expect(failed).toMatchObject({ ok: false, error: { code: "forbidden", message: "not for you", status: 403 } });
    });
  });

  it("ignores an answer from another device and takes the target's", async () => {
    await withDevices(async (laptop, box) => {
      const answer = laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status" });
      const call = await box.nextFrame(isToolCall);
      laptop.send({ type: "tool_result", call_id: call.call_id, ok: true, result: { forged: true } });
      box.send({ type: "tool_result", call_id: call.call_id, ok: true, result: { real: true } });
      expect(okResult(await answer).result).toEqual({ real: true });
    });
  });

  it("times out, says the tool may have run, and drops the late answer", async () => {
    await withDevices(async (laptop, box) => {
      const late = await laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status", timeout_seconds: 1 });
      expect(late).toMatchObject({ ok: false, error: { code: "tool_timeout", status: 504 } });
      const call = await box.nextFrame(isToolCall);
      box.send({ type: "tool_result", call_id: call.call_id, ok: true, result: { late: true } });

      const next = laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status" });
      const second = await box.nextNewFrame((frame) => isToolCall(frame) && frame.call_id !== call.call_id);
      box.send({ type: "tool_result", call_id: second.call_id, ok: true, result: { on: "time" } });
      expect(okResult(await next).result).toEqual({ on: "time" });
    });
  });

  it("reports an unknown outcome when the device disconnects mid-call", async () => {
    const laptop = await connectDevice({ host: "laptop" });
    const box = await toolDevice();
    try {
      await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
      const answer = laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status" });
      await box.nextFrame(isToolCall);
      box.close();
      await box.closed;
      expect(await answer).toMatchObject({ ok: false, error: { code: "tool_outcome_unknown", status: 502 } });
      // Within the grace the device is still listed, but a call needs it connected.
      expect(errorCode(await laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status" }))).toBe(
        "device_offline",
      );
    } finally {
      laptop.close();
      await laptop.closed;
    }
  });

  it("refuses a tool the device does not declare without sending anything", async () => {
    await withDevices(async (laptop, box) => {
      expect(errorCode(await laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "deploy" }))).toBe("unknown_tool");
      expect(box.frames.some(isToolCall)).toBe(false);
    });
  });

  it("holds at most 16 calls waiting on one device", async () => {
    await withDevices(async (laptop) => {
      const waiting = Array.from({ length: 16 }, () =>
        laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status", timeout_seconds: 2 }),
      );
      await expect
        .poll(() =>
          runInDurableObject(routerStub(), (instance) => (instance as unknown as { pendingTools: Map<string, unknown> }).pendingTools.size),
        )
        .toBe(16);
      expect(errorCode(await laptop.call(BOT_DEVELOPER, "call_device_tool", { device: BOX, tool: "build_status" }))).toBe(
        "device_busy",
      );
      for (const frame of await Promise.all(waiting)) expect(errorCode(frame)).toBe("tool_timeout");
    });
  });
});

describe("through the Remote MCP device", () => {
  it("lets an MCP client call a device's tool, as cf:remote-mcp/muse", async () => {
    const box = await toolDevice();
    try {
      const response = SELF.fetch(`${ORIGIN}/muse/mcp`, {
        method: "POST",
        headers: { "content-type": "application/json", ...authHeaders() },
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          method: "tools/call",
          params: { name: "call_device_tool", arguments: { device: BOX, tool: "build_status", arguments: { repo: "x" } } },
        }),
      });
      const call = await box.nextFrame(isToolCall);
      expect(call.caller).toBe("cf:remote-mcp/muse");
      box.send({ type: "tool_result", call_id: call.call_id, ok: true, result: { content: [{ type: "text", text: "green" }] } });
      const body = (await (await response).json()) as { result: { isError: boolean; structuredContent: Frame } };
      expect(body.result.isError).toBe(false);
      expect(body.result.structuredContent).toMatchObject({ device_id: BOX, tool: "build_status" });
    } finally {
      box.close();
      await box.closed;
    }
  });
});
