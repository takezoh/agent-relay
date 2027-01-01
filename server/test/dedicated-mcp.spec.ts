import { env, evictDurableObject, reset, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { RELAY_NOTICE } from "../src/contract/notice.js";
import { sha256 } from "../src/devices/dots/index.js";
import { RemoteMcpDevice } from "../src/mounts/mcp/host.js";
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

it("delivers one notification per message to Muse and never moves its read position", async () => {
  const muse = stub("remote-mcp");
  const notices: string[] = [];
  const gmail = vi.spyOn(globalThis, "fetch").mockImplementation(async (target, init) => {
    expect(init?.method).toBe("POST");
    expect(new Request(target, init).redirect).toBe("manual");
    if (String(target) === "https://oauth2.googleapis.com/token") {
      return Response.json({ access_token: "fake-access" });
    }
    expect(String(target)).toBe("https://gmail.googleapis.com/gmail/v1/users/me/messages/send");
    const { raw } = JSON.parse(String(init?.body));
    const bytes = Uint8Array.from(atob(String(raw).replaceAll("-", "+").replaceAll("_", "/")), c => c.charCodeAt(0));
    notices.push(new TextDecoder().decode(bytes));
    return Response.json({ id: "fake-gmail-id" });
  });
  await runInDurableObject(muse, (instance) => {
    Object.assign(Reflect.get(instance, "env"), {
      MUSE_GMAIL_CLIENT_ID: "fake-client",
      MUSE_GMAIL_CLIENT_SECRET: "fake-secret",
      MUSE_GMAIL_REFRESH_TOKEN: "fake-refresh",
    });
  });
  const laptop = await connectDevice({ host: "mcp-tests" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    const original = await muse.fetch("https://internal/mcp", {
      method: "POST", headers: { "x-relay-mcp-agent": "muse" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "list_agents" } }),
    });
    expect((await original.json<Record<string, any>>()).result.structuredContent.agents
      .find((agent: { self: boolean }) => agent.self).agent).toBe(MUSE);

    const handshake = await rpc("/muse/mcp", "initialize");
    expect(handshake.result.instructions).toBe(RELAY_NOTICE);
    const listed = (await rpc("/muse/mcp", "tools/list")).result.tools.map((tool: { name: string }) => tool.name);
    // The Agent reads its unread inbox on its own turns too, so a notification
    // that never went out is still seen. mark_notified is the device's own op.
    expect(listed).toEqual(expect.arrayContaining([
      "list_messages", "get_message", "acknowledge", "mark_read", "send_message", "begin_transfer",
      "transfer_status", "list_attachments", "complete_transfer", "abort_transfer",
    ]));
    expect(listed).not.toContain("mark_notified");

    const first = okResult(await laptop.call(BOT_DEVELOPER, "send_message", {
      to: MUSE, subject: "Report", body: "本文 <b>& unicode 🙂",
    }));
    const firstId = (first.message as { message_id: string }).message_id;
    const second = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "plain body" }));
    const secondId = (second.message as { message_id: string }).message_id;
    await vi.waitFor(() => expect(notices).toHaveLength(2));
    const firstNotice = notices.find(notice => notice.includes(firstId));
    const secondNotice = notices.find(notice => notice.includes(secondId));
    expect(firstNotice).toBeDefined();
    expect(secondNotice).toBeDefined();
    // The mail is the notification: the id and the delivery notice, nothing
    // of the message itself.
    const notice = [firstId, ...RELAY_NOTICE.split("\n")].join("\r\n");
    expect(firstNotice).toContain("Subject: Agent Relay message");
    expect(firstNotice).toContain(notice);
    expect(firstNotice).not.toContain("本文 <b>& unicode 🙂");
    expect(firstNotice).toContain("From: owner@example.test");
    expect(firstNotice).toContain("To: muse@example.test");
    expect(secondNotice).toContain([secondId, ...RELAY_NOTICE.split("\n")].join("\r\n"));
    // Notified, not read: the device said it sent the notification, and the
    // Agent's own read position has not moved.
    expect((await tool("/muse/mcp", "get_message", { message_id: firstId })).message.state).toBe("notified");
    expect((await tool("/muse/mcp", "list_messages", { unnotified_only: true })).messages).toEqual([]);
    expect(gmail).toHaveBeenCalledTimes(4);

    // The router wakes Muse without a socket, and a check-in must not send the
    // same notice again: the router holds the notified state.
    expect(await runInDurableObject(routerStub(), (_instance, state) => state.getWebSockets().length)).toBe(1);
    expect(await runDurableObjectAlarm(muse)).toBe(true);
    await tool("/muse/mcp", "list_agents");
    await new Promise(resolve => setTimeout(resolve, 100));
    expect(notices).toHaveLength(2);
    expect(gmail).toHaveBeenCalledTimes(4);

    // A failed email leaves the message unnotified, so a later scan retries it.
    const encode = globalThis.btoa.bind(globalThis);
    const broken = vi.spyOn(globalThis, "btoa").mockImplementation(value => {
      if (value.startsWith("From: owner@example.test")) throw new Error("fixture MIME conversion failed");
      return encode(value);
    });
    const failed = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "never mailed" }));
    const failedId = (failed.message as { message_id: string }).message_id;
    await vi.waitFor(() => expect(broken.mock.calls.some(([value]) => value.startsWith("From: owner@example.test"))).toBe(true));
    expect((await tool("/muse/mcp", "get_message", { message_id: failedId })).message.state).toBe("delivered");
    expect((await tool("/muse/mcp", "list_messages", { unnotified_only: true })).messages
      .map((message: { message_id: string }) => message.message_id)).toEqual([failedId]);
    expect(notices).toHaveLength(2);
  } finally {
    laptop.close();
    await laptop.closed;
  }
});

it("delivers the same notification for a message that carries a file", async () => {
  const muse = stub("remote-mcp");
  const notices: string[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (target, init) => {
    const url = String(target);
    if (url === "https://oauth2.googleapis.com/token") return Response.json({ access_token: "fake-access" });
    if (url === "https://gmail.googleapis.com/gmail/v1/users/me/messages/send") {
      const { raw } = JSON.parse(String(init?.body));
      const bytes = Uint8Array.from(atob(String(raw).replaceAll("-", "+").replaceAll("_", "/")), c => c.charCodeAt(0));
      notices.push(new TextDecoder().decode(bytes));
      return Response.json({ id: "fake-gmail-id" });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await runInDurableObject(muse, (instance) => {
    Object.assign(Reflect.get(instance, "env"), {
      MUSE_GMAIL_CLIENT_ID: "fake-client",
      MUSE_GMAIL_CLIENT_SECRET: "fake-secret",
      MUSE_GMAIL_REFRESH_TOKEN: "fake-refresh",
    });
  });
  const laptop = await connectDevice({ host: "mcp-tests" });
  try {
    await tool("/muse/mcp", "list_agents");
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    const begin = okResult(await laptop.call(BOT_DEVELOPER, "begin_transfer", { name: "hello.txt", size: 5 }));
    const upload = begin.upload as { url: string; capability: string };
    const put = await SELF.fetch(upload.url.replace("{index}", "0"), {
      method: "PUT",
      headers: { authorization: "Bearer " + upload.capability },
      body: "hello",
    });
    expect(put.status).toBe(201);
    okResult(await laptop.call(BOT_DEVELOPER, "complete_transfer", { transfer_id: begin.transfer_id }));
    const sent = okResult(await laptop.call(BOT_DEVELOPER, "send_message", {
      to: MUSE, body: "see file", attachments: [begin.transfer_id],
    }));
    const id = (sent.message as { message_id: string }).message_id;
    await vi.waitFor(() => expect(notices).toHaveLength(1));
    const notice = notices[0]!;
    // Attachments are not named in the mail either: the message id reaches
    // them through list_attachments.
    expect(notice).toContain([id, ...RELAY_NOTICE.split("\n")].join("\r\n"));
    expect(notice).not.toContain("see file");
    expect(notice).not.toContain("list_attachments");
    const listed = okResult(await laptop.call(BOT_DEVELOPER, "list_attachments", { message_id: id }));
    expect((listed.attachments as { transfer_id: string; state: string }[]).map((a) => [a.transfer_id, a.state]))
      .toEqual([[begin.transfer_id, "complete"]]);
    await vi.waitFor(async () => expect((await tool("/muse/mcp", "get_message", { message_id: id })).message.state)
      .toBe("notified"));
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
  let redirectEgress = false;
  const statuses = [503, 204, 410, 413];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (target, init) => {
    expect(String(target)).toBe("https://egress.example.com/deliver");
    expect(new Request(target, init).redirect).toBe("manual");
    expect(new Headers(init?.headers).get("authorization")).toBe("Bearer local-fake-egress-token");
    if (redirectEgress) return Response.redirect("https://redirect.example.com/");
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

  redirectEgress = true;
  expect((await rpc(path, "events/subscribe", event)).error).toMatchObject({ code: -32015, data: { reason: "challenge_failed" } });
  expect(challenges).toHaveLength(0);
  redirectEgress = false;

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
    const dotsSent = okResult(await laptop.call(BOT_DEVELOPER, "send_message", {
      to: `cf:${dotsName}/dots`, body: "Private Dots body",
    }));
    const dotsId = (dotsSent.message as { message_id: string }).message_id;
    await vi.waitFor(() => expect(deliveries).toHaveLength(1), { timeout: 4000 });
    const first = deliveries[0];
    if (!first) throw new Error("Missing event delivery");
    expect(first.url).toBe(callback);
    expect(first.headers["webhook-signature"]).toBe(
      `${await expectedSignature(first, rotatedSecret)} ${await expectedSignature(first, secret)}`,
    );
    // The event is the delivery: the message id, and nothing of the message.
    expect(JSON.parse(first.body)).toMatchObject({
      eventId: first.headers["webhook-id"], name: "inbox.unread", cursor: null, data: { message_id: dotsId },
    });
    expect(Object.keys(JSON.parse(first.body).data)).toEqual(["message_id"]);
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

type CallTool = (agentId: string, tool: string, args: Record<string, unknown>) => Promise<unknown>;

/** The Remote MCP device's router calls, as (agent, tool), across every instance. */
function spyRouterCalls() {
  const spy = vi.spyOn(RemoteMcpDevice.prototype as unknown as { callTool: CallTool }, "callTool");
  return (tool: string) => spy.mock.calls.filter((call) => call[1] === tool).length;
}

/**
 * Mark the live instance, evict it, and return a check that a later instance is
 * a new one. Eviction waits for the instance's pending work, such as a Dots
 * callback challenge's 10 s abort timer.
 */
async function evict(object: DurableObjectStub) {
  await runInDurableObject(object, (instance) => { Reflect.set(instance, "evictionMarker", true); });
  await evictDurableObject(object);
  return () => runInDurableObject(object, (instance) => Reflect.get(instance, "evictionMarker"));
}

it("wakes an evicted Muse with the router's notify and mails a new message once", async () => {
  const muse = stub("remote-mcp");
  const notices: string[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (target, init) => {
    const url = String(target);
    if (url === "https://oauth2.googleapis.com/token") return Response.json({ access_token: "fake-access" });
    if (url === "https://gmail.googleapis.com/gmail/v1/users/me/messages/send") {
      const { raw } = JSON.parse(String(init?.body));
      const bytes = Uint8Array.from(atob(String(raw).replaceAll("-", "+").replaceAll("_", "/")), c => c.charCodeAt(0));
      notices.push(new TextDecoder().decode(bytes));
      return Response.json({ id: "fake-gmail-id" });
    }
    throw new Error("unexpected fetch: " + url);
  });
  const routerCalls = spyRouterCalls();
  // The Worker's env object outlives an instance, so the credentials survive the eviction.
  await runInDurableObject(muse, (instance) => {
    Object.assign(Reflect.get(instance, "env"), {
      MUSE_GMAIL_CLIENT_ID: "fake-client", MUSE_GMAIL_CLIENT_SECRET: "fake-secret", MUSE_GMAIL_REFRESH_TOKEN: "fake-refresh",
    });
  });
  const laptop = await connectDevice({ host: "evict-tests" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    await tool("/muse/mcp", "list_agents");
    const marker = await evict(muse);

    const sent = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: MUSE, body: "after sleep" }));
    const id = (sent.message as { message_id: string }).message_id;
    await vi.waitFor(() => expect(notices).toHaveLength(1));
    await vi.waitFor(() => expect(routerCalls("mark_notified")).toBe(1));
    expect(notices[0]).toContain(id);
    expect(await marker()).toBeUndefined();
    expect((await tool("/muse/mcp", "get_message", { message_id: id })).message.state).toBe("notified");

    // The next check-in resyncs only what is unnotified: nothing is sent twice.
    expect(await runDurableObjectAlarm(muse)).toBe(true);
    await new Promise(resolve => setTimeout(resolve, 100));
    expect(notices).toHaveLength(1);
    expect(routerCalls("mark_notified")).toBe(1);
  } finally {
    laptop.close();
    await laptop.closed;
  }
});

it("wakes an evicted Dots with its name and owner restored and delivers a new message once", async () => {
  const deliveries: SignedDelivery[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_target, init) => {
    const request: SignedDelivery = JSON.parse(String(init?.body));
    const body = JSON.parse(request.body);
    if (body.type === "verification") {
      return Response.json({ challenge: body.challenge }, { headers: { "x-dots-callback-status": "200" } });
    }
    deliveries.push(request);
    return new Response(null, { headers: { "x-dots-callback-status": "204" } });
  });
  const routerCalls = spyRouterCalls();
  const path = "/dots/mcp";
  expect((await rpc(path, "events/subscribe", {
    name: "inbox.unread", arguments: {}, delivery: { mode: "webhook", url: callback, secret },
  })).result.id).toEqual(expect.any(String));
  const dotsName = `dots:${await sha256(TEST_CLIENT_ID)}`;
  const dots = stub(dotsName);
  const laptop = await connectDevice({ host: "dots-evict-tests" });
  try {
    await sayHello(laptop, [{ agent_id: BOT_DEVELOPER, name: "Developer" }]);
    await tool(path, "list_agents");
    const marker = await evict(dots);

    const sent = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `cf:${dotsName}/dots`, body: "after sleep" }));
    const id = (sent.message as { message_id: string }).message_id;
    await vi.waitFor(() => expect(deliveries).toHaveLength(1), { timeout: 4000 });
    expect(JSON.parse(deliveries[0]!.body).data).toEqual({ message_id: id });
    expect(routerCalls("mark_notified")).toBe(1);
    expect(await marker()).toBeUndefined();
    // The new instance read its name and owner back from storage: it spoke to
    // the router as the same device, and the owner still holds the subscription.
    const devices = okResult(await laptop.call(BOT_DEVELOPER, "list_devices")).devices as { device_id: string; name: string; connected: boolean }[];
    expect(devices.find((device) => device.device_id === `cf:${dotsName}`)).toMatchObject({ name: "Dots", connected: true });
    expect(await runInDurableObject(dots, (_instance, state) =>
      state.storage.sql.exec("SELECT owner FROM mcp_device").one().owner)).toBe(TEST_CLIENT_ID);
    expect(await runInDurableObject(dots, (_instance, state) =>
      state.storage.sql.exec("SELECT count(*) AS n FROM dots_outbox WHERE message_id = ?", id).one().n)).toBe(1);

    expect(await runDurableObjectAlarm(dots)).toBe(true);
    expect(deliveries).toHaveLength(1);
    expect(routerCalls("mark_notified")).toBe(1);
  } finally {
    laptop.close();
    await laptop.closed;
  }
}, 30_000);

