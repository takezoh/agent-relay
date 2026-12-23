import { env, reset, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { RELAY_NOTICE } from "../src/contract/notice.js";
import { fireRequest, fireTarget, FIRE_INTERVAL_MS, holdAfterFailure } from "../src/devices/duet/index.js";
import { duetRuntime } from "../src/devices/duet/runtime.js";
import type { DeviceContext } from "../src/mounts/mcp/device.js";
import { authHeaders, BOT_DEVELOPER, connectDevice, okResult, ORIGIN, sayHello } from "./helpers.js";

const DUET = "cf:duet/duet";
const target = { url: "https://fire.example.com/v1/tasks/trig_test/fire", token: "fake-fire-token" };
const duet = () => env.REMOTE_MCP.get(env.REMOTE_MCP.idFromName("duet"));

beforeEach(async () => { await reset(); });

async function rpc(method: string, params = {}) {
  const response = await SELF.fetch(`${ORIGIN}/duet/mcp`, {
    method: "POST",
    headers: { ...authHeaders(), "content-type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
  });
  expect(response.status).toBe(200);
  return (await response.json<Record<string, any>>()).result;
}

async function tool(name: string, args = {}) {
  const result = await rpc("tools/call", { name, arguments: args });
  expect(result.isError, JSON.stringify(result.structuredContent)).toBe(false);
  return result.structuredContent;
}

/** Mounts the Duet runtime with a fake fire port on the real host, router and storage. */
async function mount(answer: () => Response, configured = true) {
  const fires: { request: Request; text: string }[] = [];
  await tool("list_agents");
  await runInDurableObject(duet(), (instance) => {
    const context: DeviceContext = Reflect.apply(Reflect.get(instance, "deviceContext"), instance, []);
    const settings = configured ? { DUET_FIRE_URL: target.url, DUET_FIRE_TOKEN: target.token } : {};
    Reflect.set(instance, "runtime", duetRuntime("duet", { ...context, env: { ...context.env, ...settings } }, async (request) => {
      fires.push({ request, text: (await request.clone().json<{ text: string }>()).text });
      return answer();
    }));
  });
  return fires;
}

const notBefore = () => runInDurableObject(duet(), (_instance, state) =>
  state.storage.sql.exec<{ not_before: number }>("SELECT not_before FROM duet_fire").toArray()[0]?.not_before ?? 0);

const elapse = () => runInDurableObject(duet(), (_instance, state) => {
  state.storage.sql.exec("UPDATE duet_fire SET not_before = 0");
});

async function withLaptop(run: (send: (body: string) => Promise<string>) => Promise<void>) {
  const laptop = await connectDevice({ host: "duet-tests" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    await run(async (body) => {
      const sent = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: DUET, body }));
      return (sent.message as { message_id: string }).message_id;
    });
  } finally {
    laptop.close();
    await laptop.closed;
  }
}

const state = async (id: string) => (await tool("get_message", { message_id: id })).message.state;

describe("the Duet fire request", () => {
  it("carries the message ids and nothing else", async () => {
    const request = fireRequest(target, ["msg_0123456789ab", "msg_ba9876543210"]);
    expect(request.method).toBe("POST");
    expect(request.url).toBe(target.url);
    expect(request.redirect).toBe("manual");
    expect(request.headers.get("authorization")).toBe("Bearer fake-fire-token");
    expect(request.headers.get("anthropic-version")).toBe("2023-06-01");
    expect(request.headers.get("content-type")).toBe("application/json");
    expect(await request.json()).toEqual({ text: "msg_0123456789ab\nmsg_ba9876543210" });
  });

  it("needs both settings", () => {
    const { DUET_FIRE_URL: _url, DUET_FIRE_TOKEN: _token, ...rest } = env;
    expect(fireTarget(rest)).toBeNull();
    expect(fireTarget({ ...rest, DUET_FIRE_URL: target.url })).toBeNull();
    expect(fireTarget({ ...rest, DUET_FIRE_TOKEN: target.token })).toBeNull();
    expect(fireTarget({ ...rest, DUET_FIRE_URL: target.url, DUET_FIRE_TOKEN: target.token })).toEqual(target);
  });

  it("waits for Retry-After when it is longer than the pace", () => {
    expect(holdAfterFailure("1800")).toBe(1_800_000);
    expect(holdAfterFailure("5")).toBe(FIRE_INTERVAL_MS);
    expect(holdAfterFailure(null)).toBe(FIRE_INTERVAL_MS);
    expect(holdAfterFailure("Wed, 23 Dec 2026 12:00:00 GMT")).toBe(FIRE_INTERVAL_MS);
  });
});

describe("the Duet runtime", () => {
  it("fires at once, holds the pace, and sends what is left in one later fire", async () => {
    const fires = await mount(() => Response.json({ type: "routine_fire" }));
    expect((await rpc("initialize")).instructions).toBe(RELAY_NOTICE);
    await withLaptop(async (send) => {
      const first = await send("Private body");
      await vi.waitFor(() => expect(fires).toHaveLength(1));
      expect(fires[0]?.text).toBe(first);
      await vi.waitFor(async () => expect(await state(first)).toBe("notified"));
      // Notified, not read: the Agent's read position is its own.
      expect((await tool("list_messages", { unread_only: true })).messages).toHaveLength(1);

      const second = await send("Second");
      const third = await send("Third");
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires).toHaveLength(1);
      expect(await state(second)).toBe("delivered");

      await elapse();
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires.map((fire) => fire.text)).toEqual([first, `${second}\n${third}`]);
      expect(await state(second)).toBe("notified");
      expect(await state(third)).toBe("notified");

      await elapse();
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires).toHaveLength(2);
    });
  });

  it("keeps a refused message unnotified and retries it from the alarm after Retry-After", async () => {
    const answers = [
      () => new Response(null, { status: 429, headers: { "retry-after": "1800" } }),
      () => { throw new Error("connection lost"); },
      () => Response.json({ type: "routine_fire" }),
    ];
    const fires = await mount(() => answers.shift()!());
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    await withLaptop(async (send) => {
      const id = await send("Retry me");
      await vi.waitFor(async () => expect(await notBefore()).toBeGreaterThan(Date.now() + 1_700_000));
      expect(await state(id)).toBe("delivered");
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires).toHaveLength(1);

      await elapse();
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires).toHaveLength(2);
      expect(await state(id)).toBe("delivered");
      expect(await notBefore()).toBeGreaterThan(Date.now() + FIRE_INTERVAL_MS - 60_000);

      await elapse();
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires.map((fire) => fire.text)).toEqual([id, id, id]);
      expect(await state(id)).toBe("notified");
    });
  });

  it("does not fire for a message Duet has already read", async () => {
    const fires = await mount(() => Response.json({ type: "routine_fire" }));
    await withLaptop(async (send) => {
      await send("First");
      await vi.waitFor(() => expect(fires).toHaveLength(1));
      const second = await send("Read on Duet's own turn");
      await tool("acknowledge", { message_id: second });
      await elapse();
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      expect(fires).toHaveLength(1);
    });
  });

  it("keeps Duet declared only while the port is configured", async () => {
    const old = new Date(Date.now() - 6 * 86_400_000).toISOString();
    const lastCall = async () => {
      await runInDurableObject(duet(), (_instance, state) => {
        state.storage.sql.exec("UPDATE mcp_agents SET last_call_at = ? WHERE agent_id = 'duet'", old);
      });
      expect(await runDurableObjectAlarm(duet())).toBe(true);
      return runInDurableObject(duet(), (_instance, state) => state.storage.sql
        .exec<{ last_call_at: string }>("SELECT last_call_at FROM mcp_agents WHERE agent_id = 'duet'").one().last_call_at);
    };
    const fires = await mount(() => Response.json({}), false);
    expect((await rpc("initialize")).instructions).toBeUndefined();
    await withLaptop(async (send) => {
      const id = await send("No port");
      expect(await lastCall()).toBe(old);
      expect(fires).toHaveLength(0);
      expect(await state(id)).toBe("delivered");
    });
    await mount(() => Response.json({}));
    expect(await lastCall()).not.toBe(old);
  });
});
