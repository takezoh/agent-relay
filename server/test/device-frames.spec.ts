import { reset, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { carriesOverHttp } from "../src/router/domain/policy.js";
import { createSqlStore, resetLegacyStore, SCHEMA } from "../src/router/worker/store.js";
import {
  authHeaders,
  BOT_DEVELOPER,
  connectDevice,
  deviceIdFor,
  okResult,
  ORIGIN,
  routerStub,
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
  const SECRET = "router-only-secret-0123456789abcdef";
  const PING = { name: "ping", description: "answers", inputSchema: { type: "object" } };

  function declare(body: Record<string, unknown>, host?: string) {
    return SELF.fetch(`${ORIGIN}/device/tools`, {
      method: "PUT",
      headers: { ...authHeaders(), "content-type": "application/json", ...(host ? { "x-relay-host": host } : {}) },
      body: JSON.stringify(body),
    });
  }

  it("answers a tool call over HTTP with its secret, under the id its socket would have", async () => {
    const laptop = await connectDevice({ clientId: "laptop-client", host: "laptop", envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "laptop-client" } });
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    const declared = await declare({ url: "https://tools.example.com/call", secret: SECRET, tools: [PING] }, "slack-mcp");
    expect(declared.status).toBe(200);
    expect(await declared.text()).not.toContain(SECRET);

    const device = deviceIdFor(TEST_CLIENT_ID, "slack-mcp");
    const listed = okResult(await laptop.call(BOT_DEVELOPER, "list_devices"));
    expect((listed.devices as { device_id: string }[]).find((entry) => entry.device_id === device)).toMatchObject({
      connected: true,
      stale: false,
      stale_reasons: [],
    });
    const tools = okResult(await laptop.call(BOT_DEVELOPER, "get_device_tools", { device }));
    expect(JSON.stringify([listed, tools])).not.toContain(SECRET);

    const seen: { authorization?: string | null; tool?: string; caller?: string } = {};
    const stub = vi.spyOn(globalThis, "fetch").mockImplementation(async (_target, init) => {
      const frame = JSON.parse(String(init?.body));
      seen.authorization = new Headers(init?.headers).get("authorization");
      seen.tool = frame.tool;
      seen.caller = frame.caller;
      return Response.json({ ok: true, result: { answered: true } });
    });
    try {
      const answer = okResult(await laptop.call(BOT_DEVELOPER, "call_device_tool", { device, tool: "ping", arguments: {} }));
      expect(answer.result).toEqual({ answered: true });
      expect(seen).toEqual({
        authorization: `Bearer ${SECRET}`,
        tool: "ping",
        caller: `${deviceIdFor("laptop-client", "laptop")}/${BOT_DEVELOPER}`,
      });
    } finally {
      stub.mockRestore();
      laptop.close();
    }
  });

  it("refuses a declaration without a usable secret and stores no target", async () => {
    for (const secret of [undefined, "", "short", `${"x".repeat(31)} `, "x".repeat(257)]) {
      const refused = await declare({ url: "https://tools.example.com/call", tools: [PING], ...(secret === undefined ? {} : { secret }) });
      expect(refused.status).toBe(400);
      expect(await refused.json<{ error: { code: string } }>()).toMatchObject({ error: { code: "invalid_secret" } });
    }
    const target = await runInDurableObject(routerStub(), (_instance, state) =>
      state.storage.sql.exec("SELECT count(*) AS n FROM relay_device_targets").one().n);
    expect(target).toBe(0);
  });

  it("sends over HTTP under the same device id as its socket", async () => {
    const laptop = await connectDevice({ clientId: "laptop-client", host: "laptop", envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "laptop-client" } });
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    const response = await SELF.fetch(`${ORIGIN}/device/frames`, {
      method: "POST",
      headers: { ...authHeaders(), "content-type": "application/json", "x-relay-host": "slack-mcp" },
      body: JSON.stringify({
        type: "call", call_id: "c1", sender: { kind: "device" }, op: "send_message",
        args: { to: `${deviceIdFor("laptop-client", "laptop")}/${BOT_DEVELOPER}`, body: "from slack" },
      }),
    });
    const { frames } = await response.json<{ frames: { result: { message: { from: unknown } } }[] }>();
    expect(frames[0]!.result.message.from).toEqual({ kind: "device", device_id: deviceIdFor(TEST_CLIENT_ID, "slack-mcp") });
    laptop.close();
  });

  it("lets a version before secrets write a target after a rollback, and never calls it", async () => {
    await runInDurableObject(routerStub(), (_instance, state) => {
      const sql = state.storage.sql;
      // The statement the version before secrets runs on each PUT /device/tools.
      sql.exec(
        `INSERT INTO relay_device_targets (device_id, url, updated_at) VALUES (?, ?, ?)
         ON CONFLICT(device_id) DO UPDATE SET url = excluded.url, updated_at = excluded.updated_at`,
        "ws:rolled-back", "https://old.example.com/", "2026-12-01T00:00:00.000Z",
      );
      const store = createSqlStore(sql);
      expect(store.deviceTarget("ws:rolled-back")).toBeUndefined();
      store.setDeviceTarget("ws:rolled-back", { url: "https://new.example.com/", secret: SECRET }, "2026-12-01T00:00:01.000Z");
      expect(store.deviceTarget("ws:rolled-back")).toEqual({ url: "https://new.example.com/", secret: SECRET });
    });
  });

  it("drops targets stored before they carried a secret", async () => {
    await runInDurableObject(routerStub(), (_instance, state) => {
      const sql = state.storage.sql;
      sql.exec("DROP TABLE relay_device_targets");
      sql.exec("CREATE TABLE relay_device_targets (device_id TEXT PRIMARY KEY, url TEXT NOT NULL, updated_at TEXT NOT NULL)");
      sql.exec("INSERT INTO relay_device_targets VALUES ('ws:old', 'https://old.example.com/', '2026-12-01T00:00:00.000Z')");
      resetLegacyStore(sql);
      for (const statement of SCHEMA) sql.exec(statement);
      expect(sql.exec("SELECT name FROM pragma_table_info('relay_device_targets')").toArray().map((row) => row.name))
        .toContain("secret");
      expect(sql.exec("SELECT count(*) AS n FROM relay_device_targets").one().n).toBe(0);
    });
  });
});
