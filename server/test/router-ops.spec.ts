/**
 * The router operations (`call`) against fake ports: an in-memory store,
 * a settable clock, and recorded device hooks (connected, refresh, notify). No
 * Durable Object and no socket are involved.
 */

import { beforeEach, describe, expect, it } from "vitest";

import { runOp, type OpContext, type OpResult } from "../src/router/app/ops.js";
import type { RefreshOutcome } from "../src/router/domain/directory.js";
import type { Op } from "../src/contract/frames.js";
import type { Sender } from "../src/contract/agent.js";
import { MemoryStore } from "./fake-store.js";

const SEVEN_DAYS = 7 * 24 * 60 * 60;
const T0 = "2026-12-01T00:00:00.000Z";
const at = (ms: number): string => new Date(Date.parse(T0) + ms).toISOString();

const LAPTOP = "ws:laptop";
const MCP = "cf:remote-mcp";
const BOT = "c915bfa1-c423-4deb-96f3-3552d45f0222";
const MUSE: Sender = { kind: "agent", device_id: MCP, agent_id: "muse" };
const DEV_BOT: Sender = { kind: "agent", device_id: LAPTOP, agent_id: BOT };

interface Harness {
  store: MemoryStore;
  now: string;
  connected: Set<string>;
  notified: string[];
  refreshed: string[];
  refreshAnswer: (deviceId: string) => RefreshOutcome;
  ids: number;
  call(caller: Sender, op: Op, args?: Record<string, unknown>): Promise<OpResult>;
}

function harness(): Harness {
  const h: Harness = {
    store: new MemoryStore(),
    now: T0,
    connected: new Set([LAPTOP, MCP]),
    notified: [],
    refreshed: [],
    refreshAnswer: () => ({ ok: true }),
    ids: 0,
    async call(caller, op, args = {}) {
      const ctx: OpContext = {
        store: h.store,
        caller,
        principal: "machine",
        now: h.now,
        settings: { deviceGraceSeconds: 600, retentionSeconds: SEVEN_DAYS, agentsStaleSeconds: 900 },
        hasSocket: (deviceId) => h.connected.has(deviceId),
        refreshAgents: async (deviceId) => {
          h.refreshed.push(deviceId);
          return h.refreshAnswer(deviceId);
        },
        notify: (deviceId, agentId) => h.notified.push(`${deviceId}/${agentId}`),
        newMessageId: () => `msg_${(h.ids += 1).toString(16).padStart(12, "0")}`,
        callTool: async () => ({ kind: "offline" }),
      };
      return runOp(op, args, ctx);
    },
  };
  for (const [deviceId, agents] of [
    [LAPTOP, [{ agent_id: BOT, name: "Developer" }]],
    [MCP, [{ agent_id: "muse", name: "muse" }]],
  ] as const) {
    h.store.upsertDevice({ device_id: deviceId, connected_at: T0, last_seen: T0 });
    h.store.replaceAgents(deviceId, agents, T0);
  }
  return h;
}

function result(outcome: OpResult): Record<string, unknown> {
  if (!outcome.ok) throw new Error(`expected ok, got ${JSON.stringify(outcome.error)}`);
  return outcome.result;
}

function errorCode(outcome: OpResult): string {
  if (outcome.ok) throw new Error(`expected an error, got ${JSON.stringify(outcome.result)}`);
  return outcome.error.code;
}

let h: Harness;
beforeEach(() => {
  h = harness();
});

describe("caller", () => {
  it("refuses an agent its own device does not declare", async () => {
    expect(errorCode(await h.call({ kind: "agent", device_id: MCP, agent_id: "ghost" }, "list_messages"))).toBe("unknown_agent");
  });
});

describe("list_agents", () => {
  it("lists every agent of every reachable device with its address and device_id, and marks self", async () => {
    const agents = result(await h.call(MUSE, "list_agents")).agents as Record<string, unknown>[];
    expect(agents.map((agent) => agent.agent)).toEqual([`${MCP}/muse`, `${LAPTOP}/${BOT}`]);
    expect(agents.map((agent) => agent.device_id)).toEqual([MCP, LAPTOP]);
    expect(agents.find((agent) => agent.agent_id === "muse")?.self).toBe(true);
    // An Agent entry carries no device detail: that is list_devices.
    expect(agents.some((agent) => "device" in agent)).toBe(false);
    expect(h.refreshed.sort()).toEqual([MCP, LAPTOP].sort());
  });

  it("drops a device past the grace", async () => {
    h.connected.delete(LAPTOP);
    h.now = at(600_000);
    expect((result(await h.call(MUSE, "list_agents")).agents as Record<string, unknown>[]).map((a) => a.agent_id)).toEqual([
      "muse",
      BOT,
    ]);
    h.now = at(600_001);
    expect((result(await h.call(MUSE, "list_agents")).agents as Record<string, unknown>[]).map((a) => a.agent_id)).toEqual([
      "muse",
    ]);
  });
});

describe("list_devices", () => {
  it("lists every reachable device, including one with no Agents, and no Agent or tool detail", async () => {
    h.store.upsertDevice({ device_id: "ws:empty", name: "empty", connected_at: T0, last_seen: T0 });
    h.store.replaceAgents("ws:empty", [], T0);
    const devices = result(await h.call(MUSE, "list_devices")).devices as Record<string, unknown>[];
    expect(devices.map((device) => device.device_id)).toEqual([MCP, "ws:empty", LAPTOP]);
    expect(devices.find((device) => device.device_id === "ws:empty")).toMatchObject({ name: "empty" });
    for (const device of devices) {
      expect(Object.keys(device).sort()).toEqual([
        "connected",
        "device_id",
        "last_seen",
        "name",
        "platform",
        "reachable_until",
        "stale",
        "stale_reasons",
        "version",
      ]);
    }
    // A device list does not re-read Agent lists.
    expect(h.refreshed).toEqual([]);
  });

  it("reports presence and staleness, and drops a device past the grace", async () => {
    h.connected.delete(LAPTOP);
    h.now = at(600_000);
    let devices = result(await h.call(MUSE, "list_devices")).devices as Record<string, unknown>[];
    expect(devices.find((device) => device.device_id === LAPTOP)).toMatchObject({
      connected: false,
      reachable_until: at(600_000),
      stale: true,
      stale_reasons: ["offline"],
    });
    h.now = at(600_001);
    devices = result(await h.call(MUSE, "list_devices")).devices as Record<string, unknown>[];
    expect(devices.map((device) => device.device_id)).toEqual([MCP]);
  });

  it("says a device's Agent list is stale when its re-read failed", async () => {
    h.store.setAgentsRefreshError(MCP, "refresh_timeout");
    const devices = result(await h.call(MUSE, "list_devices")).devices as Record<string, unknown>[];
    expect(devices.find((device) => device.device_id === MCP)).toMatchObject({
      stale: true,
      stale_reasons: ["refresh_failed"],
    });
  });
});

describe("a routed device (no socket)", () => {
  beforeEach(() => {
    h.connected.delete(MCP);
    h.store.setDeviceObject(MCP, "remote-mcp", T0);
  });

  it("is connected while it checks in within the grace, with no offline reason", async () => {
    h.now = at(600_000);
    const devices = result(await h.call(DEV_BOT, "list_devices")).devices as Record<string, unknown>[];
    expect(devices.find((device) => device.device_id === MCP)).toMatchObject({
      connected: true,
      last_seen: T0,
      reachable_until: at(600_000),
      stale: false,
      stale_reasons: [],
    });
    const agents = result(await h.call(DEV_BOT, "list_agents")).agents as Record<string, unknown>[];
    expect(agents.map((agent) => agent.agent)).toContain(`${MCP}/muse`);
    // Its Agent list is what it declared; only a device on a socket is re-read.
    expect(h.refreshed).toEqual([LAPTOP]);
  });

  it("is notified of a stored message without being re-read", async () => {
    h.now = at(60_000);
    result(await h.call(DEV_BOT, "send_message", { to: `${MCP}/muse`, body: "hello muse" }));
    expect(h.notified).toEqual([`${MCP}/muse`]);
    expect(h.refreshed).toEqual([]);
  });

  it("is gone once it has not checked in for longer than the grace", async () => {
    h.now = at(600_001);
    const devices = result(await h.call(DEV_BOT, "list_devices")).devices as Record<string, unknown>[];
    expect(devices.map((device) => device.device_id)).toEqual([LAPTOP]);
    expect(errorCode(await h.call(DEV_BOT, "send_message", { to: `${MCP}/muse`, body: "anyone?" }))).toBe(
      "device_unreachable",
    );
    expect(h.notified).toEqual([]);
  });
});

describe("send_message", () => {
  it("stores in the recipient inbox, notifies its device, and refreshes it first", async () => {
    const sent = result(await h.call(MUSE, "send_message", { to: `${LAPTOP}/${BOT}`, body: "review please" }));
    expect(sent).toMatchObject({
      idempotent_replay: false,
      message: {
        from: { kind: "agent", device_id: MCP, agent_id: "muse" },
        to: `${LAPTOP}/${BOT}`,
        state: "delivered",
      },
    });
    expect(h.notified).toEqual([`${LAPTOP}/${BOT}`]);
    expect(h.refreshed).toEqual([LAPTOP]);
  });

  it("refuses an unreachable device and an undeclared agent (Q1)", async () => {
    expect(errorCode(await h.call(MUSE, "send_message", { to: "ws:nowhere/x", body: "hi" }))).toBe(
      "device_unreachable",
    );
    expect(errorCode(await h.call(MUSE, "send_message", { to: `${LAPTOP}/someone-else`, body: "hi" }))).toBe(
      "unknown_agent",
    );
    h.connected.delete(LAPTOP);
    h.now = at(600_001);
    expect(errorCode(await h.call(MUSE, "send_message", { to: `${LAPTOP}/${BOT}`, body: "hi" }))).toBe(
      "device_unreachable",
    );
    expect(h.notified).toEqual([]);
  });

  it("stores without a notify for a device inside the grace but disconnected", async () => {
    h.connected.delete(LAPTOP);
    h.now = at(60_000);
    result(await h.call(MUSE, "send_message", { to: `${LAPTOP}/${BOT}`, body: "while away" }));
    expect(h.notified).toEqual([]);
    expect(h.refreshed).toEqual([]);
  });

  it("replays the same key and content, refuses different content, and frees an expired key", async () => {
    const args = { to: `${LAPTOP}/${BOT}`, body: "once", idempotency_key: "k" };
    const first = result(await h.call(MUSE, "send_message", args));
    const again = result(await h.call(MUSE, "send_message", args));
    expect(again.idempotent_replay).toBe(true);
    expect((again.message as Record<string, unknown>).message_id).toBe(
      (first.message as Record<string, unknown>).message_id,
    );
    expect(errorCode(await h.call(MUSE, "send_message", { ...args, body: "changed" }))).toBe("idempotency_conflict");

    // Past retention, the row is still physically there until the lazy
    // deletion runs; the same key must still be free (v6 §1.10 hole 3).
    h.now = at(SEVEN_DAYS * 1000 + 1);
    const later = result(await h.call(MUSE, "send_message", args));
    expect(later.idempotent_replay).toBe(false);
  });

  it("threads replies and refuses a reply_to past retention", async () => {
    const first = result(await h.call(MUSE, "send_message", { to: `${LAPTOP}/${BOT}`, body: "q" }));
    const firstId = (first.message as Record<string, unknown>).message_id as string;
    const reply = result(await h.call(DEV_BOT, "send_message", { to: `${MCP}/muse`, body: "a", reply_to: firstId }));
    expect(reply.message).toMatchObject({ reply_to: firstId, thread_id: firstId });

    h.now = at(SEVEN_DAYS * 1000 + 1);
    expect(
      errorCode(await h.call(DEV_BOT, "send_message", { to: `${MCP}/muse`, body: "late", reply_to: firstId })),
    ).toBe("unknown_reply_to");
  });
});

describe("inbox, read state and retention", () => {
  async function sendToBot(body: string): Promise<string> {
    const sent = result(await h.call(MUSE, "send_message", { to: `${LAPTOP}/${BOT}`, body }));
    return (sent.message as Record<string, unknown>).message_id as string;
  }

  it("lists the inbox, filters unread, acknowledges only as the recipient", async () => {
    const id = await sendToBot("one");
    await sendToBot("two");
    let inbox = result(await h.call(DEV_BOT, "list_messages", { unread_only: true }));
    expect((inbox.messages as unknown[]).length).toBe(2);

    expect(errorCode(await h.call(MUSE, "acknowledge", { message_id: id }))).toBe("message_not_acknowledgeable");
    expect(result(await h.call(DEV_BOT, "acknowledge", { message_id: id }))).toEqual({ message_id: id, state: "read" });
    expect(result(await h.call(DEV_BOT, "acknowledge", { message_id: id }))).toEqual({ message_id: id, state: "read" });

    inbox = result(await h.call(DEV_BOT, "list_messages", { unread_only: true }));
    expect((inbox.messages as Record<string, unknown>[]).map((message) => message.body)).toEqual(["two"]);
    const sent = result(await h.call(MUSE, "get_message", { message_id: id }));
    expect(sent.message).toMatchObject({ state: "read" });
  });

  it("moves one message from delivered to notified to read, and only the recipient's device notifies it", async () => {
    const id = await sendToBot("one");
    const other = await sendToBot("two");
    expect(result(await h.call(DEV_BOT, "get_message", { message_id: id })).message).toMatchObject({ state: "delivered" });
    // The device reads what it has not notified; the Agent reads what it has not
    // read. Before a notification, both see the same message.
    expect((result(await h.call(DEV_BOT, "list_messages", { unnotified_only: true })).messages as unknown[]).length).toBe(2);
    expect((result(await h.call(DEV_BOT, "list_messages", { unread_only: true })).messages as unknown[]).length).toBe(2);

    expect(errorCode(await h.call(MUSE, "mark_notified", { message_id: id }))).toBe("message_not_notifiable");
    expect(result(await h.call(DEV_BOT, "mark_notified", { message_id: id }))).toEqual({ message_id: id, state: "notified" });
    // Idempotent, and it moves no read position: the message is still unread.
    expect(result(await h.call(DEV_BOT, "mark_notified", { message_id: id }))).toEqual({ message_id: id, state: "notified" });
    expect((result(await h.call(DEV_BOT, "list_messages", { unnotified_only: true })).messages as Record<string, unknown>[])
      .map((message) => message.message_id)).toEqual([other]);
    expect((result(await h.call(DEV_BOT, "list_messages", { unread_only: true })).messages as unknown[]).length).toBe(2);

    // The Agent's acknowledge is what makes it read, and read implies notified.
    expect(result(await h.call(DEV_BOT, "mark_read", { message_id: other }))).toEqual({ message_id: other, state: "read" });
    expect((result(await h.call(DEV_BOT, "list_messages", { unnotified_only: true })).messages as unknown[]).length).toBe(0);
    expect(errorCode(await h.call(DEV_BOT, "list_messages", { box: "sent", unnotified_only: true }))).toBe(
      "invalid_unnotified_only",
    );
  });

  it("keeps one read position per recipient: acknowledging a message reads everything up to it", async () => {
    const first = await sendToBot("one");
    await sendToBot("two");
    const third = await sendToBot("three");
    await sendToBot("four");
    result(await h.call(DEV_BOT, "acknowledge", { message_id: third }));
    const unread = result(await h.call(DEV_BOT, "list_messages", { unread_only: true }));
    expect((unread.messages as Record<string, unknown>[]).map((message) => message.body)).toEqual(["four"]);
    // The position never moves back.
    result(await h.call(DEV_BOT, "acknowledge", { message_id: first }));
    expect((result(await h.call(DEV_BOT, "list_messages", { unread_only: true })).messages as unknown[]).length).toBe(1);
    // The sender sees "read" from the recipient's position.
    expect(result(await h.call(MUSE, "get_message", { message_id: first })).message).toMatchObject({ state: "read" });
  });

  it("hides a message from third parties and after retention, inclusive at the boundary", async () => {
    const id = await sendToBot("secret");
    h.store.upsertDevice({ device_id: "ws:other", connected_at: T0, last_seen: T0 });
    h.store.replaceAgents("ws:other", [{ agent_id: "x", name: "x" }], T0);
    expect(errorCode(await h.call({ kind: "agent", device_id: "ws:other", agent_id: "x" }, "get_message", { message_id: id }))).toBe(
      "message_not_found",
    );

    h.now = at(SEVEN_DAYS * 1000);
    expect(result(await h.call(DEV_BOT, "get_message", { message_id: id })).message).toBeDefined();
    expect((result(await h.call(DEV_BOT, "list_messages", {})).messages as unknown[]).length).toBe(1);

    h.now = at(SEVEN_DAYS * 1000 + 1);
    expect(errorCode(await h.call(DEV_BOT, "get_message", { message_id: id }))).toBe("message_not_found");
    expect(errorCode(await h.call(DEV_BOT, "acknowledge", { message_id: id }))).toBe("message_not_found");
    expect((result(await h.call(DEV_BOT, "list_messages", {})).messages as unknown[]).length).toBe(0);
  });

  it("pages with an opaque cursor and lists one conversation", async () => {
    const ids = [await sendToBot("a"), await sendToBot("b"), await sendToBot("c")];
    const first = result(await h.call(DEV_BOT, "list_messages", { limit: 2 }));
    expect((first.messages as unknown[]).length).toBe(2);
    expect(first.next_cursor).toEqual(expect.any(String));
    const second = result(await h.call(DEV_BOT, "list_messages", { limit: 2, cursor: first.next_cursor }));
    expect((second.messages as Record<string, unknown>[]).map((message) => message.message_id)).toEqual([ids[2]]);
    expect(second.next_cursor).toBeNull();

    result(await h.call(DEV_BOT, "send_message", { to: `${MCP}/muse`, body: "re: a", reply_to: ids[0] }));
    const thread = result(await h.call(MUSE, "list_messages", { conversation: ids[0] }));
    expect((thread.messages as Record<string, unknown>[]).map((message) => message.body)).toEqual(["re: a"]);
    const sentThread = result(await h.call(MUSE, "list_messages", { box: "sent", conversation: ids[0] }));
    expect((sentThread.messages as Record<string, unknown>[]).map((message) => message.body)).toEqual(["a"]);
  });

  it("refuses bad list arguments with stable codes", async () => {
    expect(errorCode(await h.call(DEV_BOT, "list_messages", { box: "outbox" }))).toBe("invalid_box");
    expect(errorCode(await h.call(DEV_BOT, "list_messages", { box: "sent", unread_only: true }))).toBe(
      "invalid_unread_only",
    );
    expect(errorCode(await h.call(DEV_BOT, "list_messages", { cursor: "!!" }))).toBe("invalid_cursor");
    expect(errorCode(await h.call(DEV_BOT, "get_message", { message_id: "nope" }))).toBe("invalid_message_id");
  });
});
