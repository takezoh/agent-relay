import { env, reset, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { sha256 } from "../src/remote-mcp/dots.js";
import { authHeaders, BOT_DEVELOPER, connectDevice, fetchAs, okResult, ORIGIN, routerStub, sayHello, TEST_CLIENT_ID } from "./helpers.js";

const MUSE = "cf:remote-mcp/muse";
const DUET = "cf:duet/duet";
const callback = "https://callbacks.example.com/mcp";
const secret = `whsec_${btoa("first-key".repeat(4))}`;
const rotatedSecret = `whsec_${btoa("replacement".repeat(3))}`;

beforeEach(async () => { await reset(); });
afterEach(() => { vi.restoreAllMocks(); });

async function rpc(path: string, method: string, params = {}, owner = TEST_CLIENT_ID) {
  const init = {
    method: "POST",
    headers: { ...authHeaders({ clientId: owner }), "content-type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
  };
  const response = owner === TEST_CLIENT_ID
    ? await SELF.fetch(ORIGIN + path, init)
    : await fetchAs(path, init, { DEVICE_AUTH_STUB_CLIENT_ID: owner });
  expect(response.status).toBe(200);
  return response.json<Record<string, any>>();
}

async function tool(path: string, name: string, args = {}, owner = TEST_CLIENT_ID) {
  const { result } = await rpc(path, "tools/call", { name, arguments: args }, owner);
  expect(result.isError, JSON.stringify(result.structuredContent)).toBe(false);
  return result.structuredContent;
}

function stub(name: string) {
  return env.REMOTE_MCP.get(env.REMOTE_MCP.idFromName(name));
}

it("preserves the Muse inbox, rejects its former URL, coalesces reconnect hints and leaves Duet pull-only", async () => {
  const muse = stub("remote-mcp");
  const send = vi.fn(async () => undefined);
  await runInDurableObject(muse, (instance) => {
    const instanceEnv: RelayEnv = Reflect.get(instance, "env");
    Object.assign(instanceEnv, {
      MUSE_EMAIL: { send },
      MUSE_EMAIL_FROM: "sender@example.com",
      MUSE_EMAIL_TO: "muse@example.com",
    });
  });
  const laptop = await connectDevice({ host: "mcp-tests" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    // Establish the original DO and router address before using the new endpoint.
    const original = await muse.fetch("https://internal/mcp", {
      method: "POST", headers: { "x-relay-mcp-agent": "muse" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "list_agents" } }),
    });
    expect((await original.json<Record<string, any>>()).result.structuredContent.agents
      .find((agent: { self: boolean }) => agent.self).agent).toBe(MUSE);
    expect((await tool("/duet/mcp", "list_agents")).agents.find((agent: { self: boolean }) => agent.self).agent).toBe(DUET);
    expect((await rpc("/duet/mcp", "initialize")).result.capabilities).toEqual({ tools: { listChanged: false } });
    okResult(await laptop.call(BOT_DEVELOPER, "send_message", {
      to: MUSE, body: "Private Muse body", idempotency_key: "same-muse-message",
    }));
    await vi.waitFor(() => expect(send).toHaveBeenCalledTimes(1));
    expect(send).toHaveBeenCalledWith({
      from: "sender@example.com", to: "muse@example.com", subject: "Agent Relay has unread mail",
      text: "Muse has unread messages. Open Muse to read your relay inbox.",
    });
    expect((await tool("/muse/mcp", "list_messages", { unread_only: true })).messages[0].body).toBe("Private Muse body");
    for (const path of ["/mcp/muse", "/mcp/muse/", "/mcp//muse", "/mcp/%6duse"]) {
      const response = await SELF.fetch(ORIGIN + path, {
        method: "POST", redirect: "manual", headers: authHeaders(),
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize" }),
      });
      expect(response.status, path).toBe(404);
      expect(response.headers.get("location"), path).toBeNull();
      expect(await response.json(), path).not.toHaveProperty("jsonrpc");
    }
    const retiredGet = await SELF.fetch(ORIGIN + "/mcp/muse", { redirect: "manual" });
    expect(retiredGet.status).toBe(404);
    expect(retiredGet.headers.get("location")).toBeNull();
    await runInDurableObject(routerStub(), (_instance, state) => {
      for (const socket of state.getWebSockets("cf:remote-mcp")) socket.close(1001, "test resync");
    });
    expect(await runDurableObjectAlarm(muse)).toBe(true);
    expect(send).toHaveBeenCalledTimes(1);

    okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: DUET, body: "Private Duet body" }));
    expect((await tool("/duet/mcp", "list_messages", { unread_only: true })).messages[0].body).toBe("Private Duet body");
    expect((await tool("/muse/mcp", "list_messages", { unread_only: true })).messages).toHaveLength(1);
    expect(send).toHaveBeenCalledTimes(1);
  } finally {
    laptop.close();
    await laptop.closed;
  }
});

interface SignedDelivery {
  url: string;
  body: string;
  headers: Record<string, string>;
}

async function expectedSignature(request: SignedDelivery, signingSecret: string) {
  const { headers, body } = request;
  const bytes = Uint8Array.from(atob(signingSecret.slice(6)), (character) => character.charCodeAt(0));
  const key = await crypto.subtle.importKey("raw", bytes, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const data = new TextEncoder().encode(`${headers["webhook-id"]}.${headers["webhook-timestamp"]}.${body}`);
  const mac = await crypto.subtle.sign("HMAC", key, data);
  return `v1,${btoa(String.fromCharCode(...new Uint8Array(mac)))}`;
}

it("verifies and signs Dots deliveries, retries with the same ID, and isolates subscriptions and inboxes", async () => {
  const challenges: SignedDelivery[] = [];
  const deliveries: SignedDelivery[] = [];
  let validChallenge = true;
  const statuses = [503, 204, 410, 413];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (target, init) => {
    expect(String(target)).toBe("https://egress.example.com/deliver");
    expect(init?.redirect).toBe("error");
    expect(new Headers(init?.headers).get("authorization")).toBe("Bearer local-fake-egress-token");
    const request: SignedDelivery = JSON.parse(String(init?.body));
    const body = JSON.parse(request.body);
    if (body.type === "verification") {
      challenges.push(request);
      return Response.json({ challenge: validChallenge ? body.challenge : "wrong" }, { headers: { "x-dots-callback-status": "200" } });
    }
    deliveries.push(request);
    return new Response(null, { headers: { "x-dots-callback-status": String(statuses.shift() ?? 204) } });
  });
  const path = "/dots/mcp";
  const event = { name: "inbox.unread", arguments: {}, delivery: { mode: "webhook", url: callback, secret } };
  expect((await rpc(path, "initialize")).result.capabilities.events).toEqual({});
  expect((await rpc(path, "events/list")).result.events[0].name).toBe("inbox.unread");
  expect((await rpc(path, "events/subscribe", {
    ...event, delivery: { ...event.delivery, url: "https://127.0.0.1/mcp" },
  })).error).toMatchObject({ code: -32015, data: { reason: "destination_rejected" } });
  expect(challenges).toHaveLength(0);

  validChallenge = false;
  expect((await rpc(path, "events/subscribe", event)).error).toMatchObject({ code: -32015, data: { reason: "challenge_failed" } });
  validChallenge = true;
  const subscription = (await rpc(path, "events/subscribe", event)).result;
  expect(subscription).toMatchObject({ cursor: null, truncated: false });
  const verified = challenges[1];
  if (!verified) throw new Error("Missing callback challenge");
  expect(verified.headers["webhook-signature"]).toBe(await expectedSignature(verified, secret));
  expect(verified.headers["X-MCP-Subscription-Id"]).toBe(subscription.id);
  expect((await rpc(path, "events/subscribe", event)).result.id).toBe(subscription.id);
  expect(challenges).toHaveLength(2);
  expect((await rpc(path, "events/subscribe", { ...event, delivery: { ...event.delivery, secret: rotatedSecret } })).result.id)
    .toBe(subscription.id);
  expect(challenges).toHaveLength(3);
  expect((await rpc(path, "events/unsubscribe", event, "dots-other")).result).toEqual({});

  const dotsName = `dots:${await sha256(TEST_CLIENT_ID)}`;
  const dots = stub(dotsName);
  const laptop = await connectDevice({ host: "dots-tests" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    await tool(path, "list_agents");
    okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `cf:${dotsName}/dots`, body: "Private Dots body" }));
    await vi.waitFor(() => expect(deliveries).toHaveLength(1), { timeout: 4000 });
    const first = deliveries[0];
    if (!first) throw new Error("Missing event delivery");
    expect(first.url).toBe(callback);
    expect(first.headers["webhook-signature"]).toBe(
      `${await expectedSignature(first, rotatedSecret)} ${await expectedSignature(first, secret)}`,
    );
    expect(JSON.parse(first.body)).toMatchObject({
      eventId: first.headers["webhook-id"], name: "inbox.unread", data: { unread: true }, cursor: null,
    });
    expect(first.body).not.toContain("Private Dots body");
    expect((await tool(path, "list_messages", { unread_only: true }, "dots-other")).messages).toEqual([]);
    expect((await tool(path, "list_messages", { unread_only: true })).messages[0].body).toBe("Private Dots body");
    await runInDurableObject(dots, (_instance, state) => {
      state.storage.sql.exec("UPDATE dots_outbox SET due = 0 WHERE due IS NOT NULL");
    });
    expect(await runDurableObjectAlarm(dots)).toBe(true);
    expect(deliveries).toHaveLength(2);
    expect(deliveries[1]?.body).toBe(first.body);

    okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `cf:${dotsName}/dots`, body: "Gone callback" }));
    await vi.waitFor(() => expect(deliveries).toHaveLength(3), { timeout: 4000 });
    expect(await runDurableObjectAlarm(dots)).toBe(true);
    expect(deliveries).toHaveLength(3);
    expect((await rpc(path, "events/subscribe", event)).result.id).toBe(subscription.id);
    okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `cf:${dotsName}/dots`, body: "Rejected payload" }));
    await vi.waitFor(() => expect(deliveries).toHaveLength(4), { timeout: 4000 });
    await runInDurableObject(dots, (_instance, state) => {
      state.storage.sql.exec("UPDATE dots_outbox SET due = 0 WHERE due IS NOT NULL");
    });
    expect(await runDurableObjectAlarm(dots)).toBe(true);
    expect(deliveries).toHaveLength(4);

    expect((await rpc(path, "events/unsubscribe", event)).result).toEqual({});
    expect((await rpc(path, "events/unsubscribe", event)).result).toEqual({});
    const short = (await rpc(path, "events/subscribe", { ...event, ttlMs: 1 })).result;
    await vi.waitFor(() => expect(Date.now()).toBeGreaterThan(Date.parse(short.refreshBefore)));
    okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `cf:${dotsName}/dots`, body: "Expired subscription" }));
    expect(await runDurableObjectAlarm(dots)).toBe(true);
    expect(deliveries).toHaveLength(4);
  } finally {
    laptop.close();
    await laptop.closed;
  }
});
