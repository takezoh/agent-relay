/**
 * The router through the real Worker and Durable Object: devices connect on
 * /device/ws, speak protocol v1 by hand, and call operations for their Agents or
 * for themselves.
 */

import { evictDurableObject, reset, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  BOT_REVIEWER,
  TEST_CLIENT_ID,
  connectDevice,
  deviceIdFor,
  errorCode,
  fetchAs,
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
const STUDIO = deviceIdFor(TEST_CLIENT_ID, "studio");
const BOT_A = { agent_id: BOT_DEVELOPER, name: "Developer" };
const BOT_B = { agent_id: BOT_REVIEWER, name: "Reviewer" };

async function withDevices(run: (laptop: OpenedSocket, studio: OpenedSocket) => Promise<void>): Promise<void> {
  const laptop = await connectDevice({ host: "laptop" });
  const studio = await connectDevice({ host: "studio" });
  try {
    await sayHello(laptop, [BOT_A]);
    await sayHello(studio, [BOT_B]);
    await run(laptop, studio);
  } finally {
    for (const device of [laptop, studio]) {
      device.close();
      await device.closed;
    }
  }
}

/** Move a device's last_seen into the past, as if it had been away. */
async function ageDevice(deviceId: string, seconds: number): Promise<void> {
  await runInDurableObject(routerStub(), (_instance, state) => {
    const past = new Date(Date.now() - seconds * 1000).toISOString();
    state.storage.sql.exec(`UPDATE relay_devices SET last_seen = ? WHERE device_id = ?`, past, deviceId);
  });
}

describe("connection", () => {
  it("derives the device id from the credential and the host, and answers welcome", async () => {
    const device = await connectDevice({ host: "Desktop-Example" });
    try {
      const welcome = await sayHello(device, [BOT_A]);
      expect(welcome).toEqual({ type: "welcome", protocol: 1, device_id: deviceIdFor(TEST_CLIENT_ID, "desktop-example"), agents: 1 });
    } finally {
      device.close();
      await device.closed;
    }
    const bad = await fetchAs(
      "/device/ws",
      { headers: { upgrade: "websocket", "cf-access-client-id": TEST_CLIENT_ID, "cf-access-client-secret": "test-client-secret", "x-relay-host": "a b" } },
      {},
    );
    expect(bad.status).toBe(400);
  });

  it("requires hello first and refuses another protocol revision", async () => {
    const device = await connectDevice({ host: "laptop" });
    try {
      device.send({ type: "call", call_id: "c1", sender: { kind: "agent", agent_id: BOT_DEVELOPER }, op: "list_agents", args: {} });
      expect(await device.nextFrame((frame) => frame.type === "error")).toMatchObject({ code: "hello_required" });
      device.send({ type: "hello", protocol: 2, device: {}, agents: [] });
      expect(await device.nextFrame((frame) => frame.code === "protocol_mismatch")).toMatchObject({ type: "error" });
      await device.closed;
    } finally {
      device.close();
    }
  });
});

describe("messages between devices", () => {
  it("stores a message in the protocol v1 shape: a tagged sender, no kind", async () => {
    await withDevices(async (laptop, studio) => {
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "one" }));
      const columns = await runInDurableObject(routerStub(), (_instance, state) =>
        state.storage.sql
          .exec<{ name: string }>("PRAGMA table_info(relay_messages)")
          .toArray()
          .map((row) => String(row.name)),
      );
      expect(columns).toContain("from_kind");
      expect(columns).not.toContain("kind");
    });
  });

  it("lets the device itself send, and keeps it out of every inbox and reply target", async () => {
    await withDevices(async (laptop, studio) => {
      const sent = okResult(
        await laptop.callAsDevice("send_message", {
          to: `${STUDIO}/${BOT_REVIEWER}`,
          body: "the nightly backup finished",
          idempotency_key: "device-1",
        }),
      );
      const message = sent.message as Frame;
      expect(sent.idempotent_replay).toBe(false);
      expect(message.from).toEqual({ kind: "device", device_id: LAPTOP });
      expect(await studio.nextFrame((frame) => frame.type === "notify")).toEqual({
        type: "notify",
        agent_id: BOT_REVIEWER,
      });

      // The recipient reads it like any message.
      const inbox = okResult(await studio.call(BOT_REVIEWER, "list_messages", { unread_only: true }));
      expect((inbox.messages as Frame[]).map((m) => m.from)).toEqual([{ kind: "device", device_id: LAPTOP }]);

      // The device sends; it never reads, acknowledges or calls tools.
      expect(errorCode(await laptop.callAsDevice("list_messages"))).toBe("agent_only");
      expect(errorCode(await laptop.callAsDevice("acknowledge", { message_id: message.message_id }))).toBe("agent_only");
      expect(errorCode(await laptop.callAsDevice("get_device_tools", { device: LAPTOP }))).toBe("agent_only");

      // A device has no inbox, so its message cannot be answered.
      expect(
        errorCode(
          await studio.call(BOT_REVIEWER, "send_message", {
            to: `${LAPTOP}/${BOT_DEVELOPER}`,
            body: "thanks",
            reply_to: message.message_id,
          }),
        ),
      ).toBe("message_not_replyable");

      // Its idempotency keys are its own, not its Agents'.
      const replay = okResult(
        await laptop.callAsDevice("send_message", {
          to: `${STUDIO}/${BOT_REVIEWER}`,
          body: "the nightly backup finished",
          idempotency_key: "device-1",
        }),
      );
      expect(replay.idempotent_replay).toBe(true);
      const agentSend = okResult(
        await laptop.call(BOT_DEVELOPER, "send_message", {
          to: `${STUDIO}/${BOT_REVIEWER}`,
          body: "the nightly backup finished",
          idempotency_key: "device-1",
        }),
      );
      expect(agentSend.idempotent_replay).toBe(false);
    });
  });

  it("stores in the recipient inbox, notifies its device, and shows the read state to the sender", async () => {
    await withDevices(async (laptop, studio) => {
      const sent = okResult(
        await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "please review" }),
      );
      const message = sent.message as Frame;
      expect(message).toMatchObject({
        from: { kind: "agent", device_id: LAPTOP, agent_id: BOT_DEVELOPER },
        state: "delivered",
      });

      expect(await studio.nextFrame((frame) => frame.type === "notify")).toEqual({ type: "notify", agent_id: BOT_REVIEWER });

      const inbox = okResult(await studio.call(BOT_REVIEWER, "list_messages", { unread_only: true }));
      expect((inbox.messages as Frame[]).map((m) => m.body)).toEqual(["please review"]);
      okResult(await studio.call(BOT_REVIEWER, "acknowledge", { message_id: message.message_id }));

      const seen = okResult(await laptop.call(BOT_DEVELOPER, "get_message", { message_id: message.message_id }));
      expect(seen.message).toMatchObject({ state: "read" });

      const reply = okResult(
        await studio.call(BOT_REVIEWER, "send_message", {
          to: `${LAPTOP}/${BOT_DEVELOPER}`,
          body: "looks good",
          reply_to: message.message_id,
        }),
      );
      expect(reply.message).toMatchObject({ thread_id: message.message_id });
      expect(await laptop.nextFrame((frame) => frame.type === "notify")).toEqual({ type: "notify", agent_id: BOT_DEVELOPER });
    });
  });

  it("lists every agent of every reachable device and re-reads connected devices first", async () => {
    await withDevices(async (laptop, studio) => {
      // The studio's next answer no longer has the Reviewer.
      studio.answerRefreshWith([{ agent_id: "new-agent", name: "New" }]);
      const listed = okResult(await laptop.call(BOT_DEVELOPER, "list_agents"));
      const agents = listed.agents as Frame[];
      expect(agents.map((agent) => agent.agent).sort()).toEqual(
        [`${LAPTOP}/${BOT_DEVELOPER}`, `${STUDIO}/new-agent`].sort(),
      );
      expect(agents.map((agent) => agent.device_id)).toEqual([LAPTOP, STUDIO]);
      expect(agents.find((agent) => agent.self)?.agent_id).toBe(BOT_DEVELOPER);
      expect(
        errorCode(await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "gone" })),
      ).toBe("unknown_agent");
    });
  });

  it("refuses a caller its own device does not declare", async () => {
    await withDevices(async (laptop) => {
      expect(errorCode(await laptop.call(BOT_REVIEWER, "list_messages"))).toBe("unknown_agent");
    });
  });

  it("reports a silent device as stale in list_devices after its re-read times out", async () => {
    await withDevices(async (laptop, studio) => {
      studio.answerRefreshWith(null);
      okResult(await laptop.call(BOT_DEVELOPER, "list_agents"));
      const listed = okResult(await laptop.call(BOT_DEVELOPER, "list_devices"));
      const device = (listed.devices as Frame[]).find((entry) => entry.device_id === STUDIO);
      expect(device).toMatchObject({ stale: true, stale_reasons: ["refresh_failed"] });
    });
  });
});

describe("reachability and resync", () => {
  it("keeps mail for a device inside the grace and notifies it again on hello", async () => {
    const laptop = await connectDevice({ host: "laptop" });
    try {
      await sayHello(laptop, [BOT_A]);
      const studio = await connectDevice({ host: "studio" });
      await sayHello(studio, [BOT_B]);
      studio.close();
      await studio.closed;

      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "while away" }));

      const back = await connectDevice({ host: "studio" });
      try {
        await sayHello(back, [BOT_B]);
        expect(await back.nextFrame((frame) => frame.type === "notify")).toEqual({ type: "notify", agent_id: BOT_REVIEWER });
        const inbox = okResult(await back.call(BOT_REVIEWER, "list_messages", { unread_only: true }));
        expect((inbox.messages as Frame[]).map((m) => m.body)).toEqual(["while away"]);
      } finally {
        back.close();
        await back.closed;
      }
    } finally {
      laptop.close();
      await laptop.closed;
    }
  });

  it("refuses a device past the grace (Q1) and drops it from list_agents", async () => {
    const laptop = await connectDevice({ host: "laptop" });
    try {
      await sayHello(laptop, [BOT_A]);
      const studio = await connectDevice({ host: "studio" });
      await sayHello(studio, [BOT_B]);
      studio.close();
      await studio.closed;
      await ageDevice(STUDIO, 601);

      expect(
        errorCode(await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "late" })),
      ).toBe("device_unreachable");
      const listed = okResult(await laptop.call(BOT_DEVELOPER, "list_agents"));
      expect((listed.agents as Frame[]).map((agent) => agent.agent_id)).toEqual([BOT_DEVELOPER]);
    } finally {
      laptop.close();
      await laptop.closed;
    }
  });
});

describe("retention", () => {
  it("hides and lazily deletes messages past the retention period", async () => {
    await withDevices(async (laptop, studio) => {
      const sent = okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "old" }));
      const id = (sent.message as Frame).message_id as string;
      await runInDurableObject(routerStub(), (_instance, state) => {
        const past = new Date(Date.now() - (7 * 24 * 60 * 60 + 60) * 1000).toISOString();
        state.storage.sql.exec(`UPDATE relay_messages SET created_at = ? WHERE id = ?`, past, id);
      });
      expect(errorCode(await studio.call(BOT_REVIEWER, "get_message", { message_id: id }))).toBe("message_not_found");
      const left = await runInDurableObject(routerStub(), (_instance, state) =>
        state.storage.sql.exec(`SELECT COUNT(*) AS n FROM relay_messages`).toArray()[0]?.n,
      );
      expect(left).toBe(0);
    });
  });
});

describe("hibernation", () => {
  it("keeps the socket, its hello and the state across an eviction", async () => {
    await withDevices(async (laptop, studio) => {
      okResult(await laptop.call(BOT_DEVELOPER, "send_message", { to: `${STUDIO}/${BOT_REVIEWER}`, body: "before" }));
      await evictDurableObject(routerStub(), { webSockets: "hibernate" });
      const inbox = okResult(await studio.call(BOT_REVIEWER, "list_messages"));
      expect((inbox.messages as Frame[]).map((m) => m.body)).toEqual(["before"]);
    });
  });
});
