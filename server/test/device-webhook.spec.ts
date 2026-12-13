import { reset, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import { carriesOverHttp } from "../src/router/domain/policy.js";
import { authHeaders, connectDevice, ORIGIN, sayHello } from "./helpers.js";

beforeEach(async () => {
  await reset();
});

async function deliver(body: unknown, headers: Record<string, string> = authHeaders()) {
  return SELF.fetch(`${ORIGIN}/device/webhook`, {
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
    const response = await SELF.fetch(`${ORIGIN}/device/webhook`, {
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
