import { reset, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { carriesOverHttp } from "../src/router/domain/policy.js";
import {
  authHeaders,
  BOT_DEVELOPER,
  connectDevice,
  deviceIdFor,
  okResult,
  ORIGIN,
  sayHello,
  TEST_CLIENT_ID,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

async function deliver(body: unknown, headers: Record<string, string> = authHeaders()) {
  return SELF.fetch(`${ORIGIN}/device/frames`, {
    method: "POST",
    headers: { ...headers, "content-type": "application/json" },
    body: JSON.stringify(body),
  });
}

describe("a device delivering over HTTP", () => {
  it("answers the call with the frames it produced", async () => {
    const socket = await connectDevice({ host: "webhook-tests" });
    await sayHello(socket, []);

    const response = await deliver({
      type: "call",
      call_id: "web-1",
      // The device half of the sender is the credential; the frame names it.
      sender: { kind: "device" },
      op: "list_agents",
      args: {},
    });
    expect(response.status).toBe(200);
    const { frames } = await response.json<{ frames: { type: string; call_id?: string }[] }>();
    expect(frames).toHaveLength(1);
    expect(frames[0]).toMatchObject({ type: "call_result", call_id: "web-1" });
    socket.close();
  });

  it("refuses a frame that belongs to a connection", async () => {
    const hello = await deliver({ type: "hello", protocol: 1, device: { name: "x" }, agents: [] });
    expect(hello.status).toBe(400);
    expect(await hello.json<{ error: { code: string } }>()).toMatchObject({
      error: { code: "frame_not_delivered_over_http" },
    });
  });

  it("refuses a request with no service token", async () => {
    const response = await SELF.fetch(`${ORIGIN}/device/frames`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ type: "call", call_id: "c", sender: { kind: "device" }, op: "list_agents", args: {} }),
    });
    expect(response.status).toBeGreaterThanOrEqual(401);
    expect(response.status).toBeLessThan(404);
  });
});

describe("what a delivery over HTTP may carry", () => {
  it("takes a call and nothing that belongs to a connection", () => {
    expect(carriesOverHttp("call")).toBe(true);
    for (const type of ["hello", "ping", "agents_snapshot", "tools_snapshot", "tool_result"]) {
      expect(carriesOverHttp(type)).toBe(false);
    }
  });
});

describe("a device that declares where its tool calls go", () => {
  it("answers a tool call over HTTP when it holds no socket", async () => {
    const laptop = await connectDevice({ host: "laptop" });
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);

    const declared = await SELF.fetch(`${ORIGIN}/device/tools`, {
      method: "PUT",
      headers: { ...authHeaders(), "content-type": "application/json" },
      body: JSON.stringify({
        url: "https://tools.example.com/call",
        tools: [{ name: "ping", description: "answers", inputSchema: { type: "object" } }],
      }),
    });
    expect(declared.status).toBe(200);

    const seen: { tool?: string; caller?: string } = {};
    const stub = vi.spyOn(globalThis, "fetch").mockImplementation(async (_target, init) => {
      const frame = JSON.parse(String(init?.body));
      seen.tool = frame.tool;
      seen.caller = frame.caller;
      return Response.json({ ok: true, result: { answered: true } });
    });
    try {
      const answer = okResult(
        await laptop.call(BOT_DEVELOPER, "call_device_tool", {
          device: deviceIdFor(TEST_CLIENT_ID),
          tool: "ping",
          arguments: {},
        }),
      );
      expect(answer.result).toEqual({ answered: true });
      expect(seen.tool).toBe("ping");
      expect(seen.caller).toBe(`${deviceIdFor(TEST_CLIENT_ID, "laptop")}/${BOT_DEVELOPER}`);
    } finally {
      stub.mockRestore();
      laptop.close();
    }
  });
});
