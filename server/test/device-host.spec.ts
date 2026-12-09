/**
 * Several daemons may share one Service Token. Each sends its host name on
 * `/ws/device`, and the Worker keys the device by `stub:<client>:<host>`, so
 * their rows, bot lists, dispatches and stale cleanup stay apart.
 */

import { reset, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  BOT_REVIEWER,
  DEFAULT_BOTS,
  ORIGIN,
  TEST_CLIENT_ID,
  connectDevice,
  routerStub,
  sayHello,
  type OpenedSocket,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

const WIN = `stub:${TEST_CLIENT_ID}:<host-label>`;
const LINUX = `stub:${TEST_CLIENT_ID}:linux-host`;
const LEGACY = `stub:${TEST_CLIENT_ID}`;
const MINUTE = 60_000;

/** The admin principal is a separate device with its own id, so reads do not touch the daemons. */
async function adminCall(name: string, args: Record<string, unknown> = {}) {
  const response = await routerStub().fetch(
    new Request("https://relay.test/mcp", {
      method: "POST",
      headers: {
        "x-relay-device": "stub:ops-admin",
        "x-relay-client": "ops-admin",
        "x-relay-via": "stub",
        "x-relay-admin": "1",
        "x-relay-list-all-devices": "1",
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: { name, arguments: args },
      }),
    }),
  );
  expect(response.status).toBe(200);
  const body = await response.json<{ result: { structuredContent: Record<string, unknown> } }>();
  return body.result.structuredContent;
}

/** Connect two daemons with the same token and different host names, each with its own bots. */
async function connectTwo(): Promise<{ win: OpenedSocket; linux: OpenedSocket }> {
  const win = await connectDevice({ host: "<host-label>" });
  const linux = await connectDevice({ host: "linux-host" });
  win.answerRefreshWith([{ bot_id: BOT_DEVELOPER, name: "Developer" }]);
  linux.answerRefreshWith([{ bot_id: BOT_REVIEWER, name: "Reviewer" }]);
  await sayHello(win, [{ bot_id: BOT_DEVELOPER, name: "Developer" }], { name: "<host-label>", platform: "windows/amd64" });
  await sayHello(linux, [{ bot_id: BOT_REVIEWER, name: "Reviewer" }], { name: "linux-host", platform: "linux/amd64" });
  return { win, linux };
}

describe("device id from the host name", () => {
  it("keys each daemon by its host name, lower-cased", async () => {
    const { win, linux } = await connectTwo();
    try {
      const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
      const ids = devices.map((row) => row.device_id);
      expect(ids).toEqual(expect.arrayContaining([WIN, LINUX]));
      expect(ids).not.toContain(LEGACY);
    } finally {
      win.close();
      linux.close();
      await Promise.all([win.closed, linux.closed]);
    }
  });

  it("keeps a daemon that sends no host name on the old id", async () => {
    const legacy = await connectDevice();
    try {
      await sayHello(legacy, DEFAULT_BOTS);
      const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
      expect(devices.map((row) => row.device_id)).toContain(LEGACY);
    } finally {
      legacy.close();
      await legacy.closed;
    }
  });

  it("refuses a host name that could change the id's shape", async () => {
    const response = await SELF.fetch(`${ORIGIN}/ws/device`, {
      headers: {
        upgrade: "websocket",
        "cf-access-client-id": TEST_CLIENT_ID,
        "cf-access-client-secret": "test-client-secret",
        "x-relay-host": "bad:host name",
      },
    });
    expect(response.status).toBe(400);
    const body = await response.json<{ error: { code: string } }>();
    expect(body.error.code).toBe("invalid_device_host");
  });
});

describe("two daemons on one token", () => {
  it("lists each device's bots only under that device", async () => {
    const { win, linux } = await connectTwo();
    try {
      const winBots = await adminCall("list_bots", { device_id: WIN });
      expect((winBots.bots as { bot_id: string }[]).map((bot) => bot.bot_id)).toEqual([BOT_DEVELOPER]);
      const linuxBots = await adminCall("list_bots", { device_id: LINUX });
      expect((linuxBots.bots as { bot_id: string }[]).map((bot) => bot.bot_id)).toEqual([BOT_REVIEWER]);
    } finally {
      win.close();
      linux.close();
      await Promise.all([win.closed, linux.closed]);
    }
  });

  it("does not let one daemon's bot snapshot replace the other's", async () => {
    const { win, linux } = await connectTwo();
    try {
      // The Linux daemon pushes a snapshot of its own, and answers the next refresh with it.
      linux.answerRefreshWith([{ bot_id: BOT_REVIEWER, name: "Reviewer renamed" }]);
      linux.send({
        type: "bots_snapshot",
        observed_at: new Date().toISOString(),
        bots: [{ bot_id: BOT_REVIEWER, name: "Reviewer renamed" }],
      });
      // The Windows host's list stays its own: Developer, not the Linux names.
      const winBots = await adminCall("list_bots", { device_id: WIN });
      expect((winBots.bots as { bot_id: string; name: string }[]).map((bot) => bot.bot_id)).toEqual([
        BOT_DEVELOPER,
      ]);
      const linuxBots = await adminCall("list_bots", { device_id: LINUX });
      expect((linuxBots.bots as { name: string }[]).map((bot) => bot.name)).toEqual(["Reviewer renamed"]);
    } finally {
      win.close();
      linux.close();
      await Promise.all([win.closed, linux.closed]);
    }
  });

  it("sends a dispatch only to the daemon that holds the bot", async () => {
    const { win, linux } = await connectTwo();
    try {
      const sent = await adminCall("send_message", {
        device_id: WIN,
        bot_id: BOT_DEVELOPER,
        body: "for windows only",
      });
      expect(sent).toMatchObject({ accepted: true });

      const dispatch = await win.nextNewFrame((frame) => frame.type === "dispatch");
      expect(dispatch).toMatchObject({ message: { bot_id: BOT_DEVELOPER, body: "for windows only" } });
      // The Linux daemon received nothing for that send: no cross-talk.
      expect(linux.frames.filter((frame) => frame.type === "dispatch")).toEqual([]);
    } finally {
      win.close();
      linux.close();
      await Promise.all([win.closed, linux.closed]);
    }
  });

  it("refuses a send to a bot that only the other daemon holds", async () => {
    const { win, linux } = await connectTwo();
    try {
      const refused = await adminCall("send_message", {
        device_id: WIN,
        bot_id: BOT_REVIEWER,
        body: "reviewer lives on linux",
      });
      expect(refused.accepted).not.toBe(true);
      expect(win.frames.filter((frame) => frame.type === "dispatch")).toEqual([]);
      expect(linux.frames.filter((frame) => frame.type === "dispatch")).toEqual([]);
    } finally {
      win.close();
      linux.close();
      await Promise.all([win.closed, linux.closed]);
    }
  });

  it("expires only the device that stayed offline past the grace", async () => {
    const { win, linux } = await connectTwo();
    win.close();
    await win.closed;
    const iso = new Date(Date.now() - 11 * MINUTE).toISOString();
    await runInDurableObject(routerStub(), (_instance, state) => {
      state.storage.sql.exec(`UPDATE devices SET last_seen = ? WHERE device_id = ?`, iso, WIN);
    });
    try {
      const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
      const ids = devices.map((row) => row.device_id);
      expect(ids).not.toContain(WIN);
      expect(ids).toContain(LINUX);
      // The connected daemon is still listed and its bots are still there.
      const linuxBots = await adminCall("list_bots", { device_id: LINUX });
      expect((linuxBots.bots as { bot_id: string }[]).map((bot) => bot.bot_id)).toEqual([BOT_REVIEWER]);
    } finally {
      linux.close();
      await linux.closed;
    }
  });
});
