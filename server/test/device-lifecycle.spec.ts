/**
 * Device presence through the real Worker and Durable Object (core/presence.ts).
 *
 * A device is listed, and its bots are listed and sendable, while it is
 * connected or within the grace period (10 min). After that its row and bot
 * list are deleted by the lazy sweep, and it must connect again. The ages in
 * these tests (9 and 11 minutes) sit well away from the boundary, which the
 * pure tests in core-presence.spec.ts pin exactly.
 */

import { reset, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  BOT_REVIEWER,
  DEFAULT_BOTS,
  TEST_CLIENT_SECRET,
  callTool,
  connectDevice,
  deviceIdFor,
  routerStub,
  sayHello,
  type DeviceOptions,
  type OpenedSocket,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

const MINUTE = 60_000;
const ID_A = deviceIdFor();
const ID_B = deviceIdFor("device-b");
const B_OPTIONS: DeviceOptions = {
  clientId: "device-b",
  secret: TEST_CLIENT_SECRET,
  envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b" },
};

/**
 * Call as an admin principal, namely device B, so that reading does not touch
 * device A's row (every MCP call refreshes its own principal's last_seen).
 */
async function adminCall(name: string, args: Record<string, unknown> = {}) {
  const response = await routerStub().fetch(
    new Request("https://relay.test/mcp", {
      method: "POST",
      headers: {
        "x-relay-device": ID_B,
        "x-relay-client": "device-b",
        "x-relay-via": "stub",
        "x-relay-admin": "1",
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

/** Make a device look last seen this many minutes ago, in the Durable Object. */
async function lastSeenMinutesAgo(deviceId: string, minutes: number): Promise<void> {
  const iso = new Date(Date.now() - minutes * MINUTE).toISOString();
  await runInDurableObject(routerStub(), (_instance, state) => {
    state.storage.sql.exec(`UPDATE devices SET last_seen = ? WHERE device_id = ?`, iso, deviceId);
  });
}

async function storedDeviceIds(): Promise<string[]> {
  return runInDurableObject(routerStub(), (_instance, state) =>
    state.storage.sql
      .exec<{ device_id: string }>(`SELECT device_id FROM devices ORDER BY device_id`)
      .toArray()
      .map((row) => row.device_id),
  );
}

async function storedBotIds(deviceId: string): Promise<string[]> {
  return runInDurableObject(routerStub(), (_instance, state) =>
    state.storage.sql
      .exec<{ bot_id: string }>(`SELECT bot_id FROM bots WHERE device_id = ?`, deviceId)
      .toArray()
      .map((row) => row.bot_id),
  );
}

/** A device that connected, said hello and then disconnected. */
async function connectAndLeave(options?: DeviceOptions): Promise<void> {
  const device: OpenedSocket = await connectDevice(options);
  await sayHello(device);
  device.close();
  await device.closed;
}

/** Device B stays connected, so the admin principal is a live device. */
async function withDeviceB(body: () => Promise<void>): Promise<void> {
  const b = await connectDevice(B_OPTIONS);
  try {
    await sayHello(b, []);
    await body();
  } finally {
    b.close();
    await b.closed;
  }
}

describe("device grace period", () => {
  it("keeps an offline device and its bots inside the grace, marked stale", async () => {
    await withDeviceB(async () => {
      await connectAndLeave();
      await lastSeenMinutesAgo(ID_A, 9);

      const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
      const a = devices.find((row) => row.device_id === ID_A);
      expect(a).toMatchObject({ connected: false, stale: true, stale_reasons: ["offline"] });

      const bots = await adminCall("list_bots", { device_id: ID_A });
      expect((bots.bots as Record<string, unknown>[]).map((bot) => bot.bot_id).sort()).toEqual(
        [BOT_DEVELOPER, BOT_REVIEWER].sort(),
      );

      // Inside the grace the device is still sendable, like the bots it lists.
      const sent = await adminCall("send_message", {
        device_id: ID_A,
        bot_id: BOT_DEVELOPER,
        body: "inside grace",
      });
      expect(sent).toMatchObject({ accepted: true });
    });
  });

  it("deletes a device and its bot list once the grace has passed", async () => {
    await withDeviceB(async () => {
      await connectAndLeave();
      await lastSeenMinutesAgo(ID_A, 11);

      const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
      expect(devices.map((row) => row.device_id)).toEqual([ID_B]);
      expect(await storedDeviceIds()).toEqual([ID_B]);
      expect(await storedBotIds(ID_A)).toEqual([]);

      expect(await adminCall("list_bots", { device_id: ID_A })).toMatchObject({
        bots: [],
        devices: [],
      });

      // Sending to it is refused with a clear code, not queued to a bot that is gone.
      expect(
        await adminCall("send_message", {
          device_id: ID_A,
          bot_id: BOT_DEVELOPER,
          body: "after grace",
        }),
      ).toMatchObject({ error: { code: "device_not_live", status: 404 } });
    });
  });

  it("comes back with its list when it reconnects inside the grace", async () => {
    await withDeviceB(async () => {
      await connectAndLeave();
      await lastSeenMinutesAgo(ID_A, 9);

      const again = await connectDevice();
      try {
        await sayHello(again, DEFAULT_BOTS);
        again.answerRefreshWith(DEFAULT_BOTS);
        const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
        expect(devices.find((row) => row.device_id === ID_A)).toMatchObject({
          connected: true,
          stale: false,
        });
        const bots = await adminCall("list_bots", { device_id: ID_A });
        expect(bots.bots).toHaveLength(DEFAULT_BOTS.length);
      } finally {
        again.close();
        await again.closed;
      }
    });
  });

  it("is recorded anew when it reconnects after the grace", async () => {
    await withDeviceB(async () => {
      await connectAndLeave();
      await lastSeenMinutesAgo(ID_A, 11);
      expect(await adminCall("list_devices")).toMatchObject({
        devices: [expect.objectContaining({ device_id: ID_B })],
      });

      const again = await connectDevice();
      try {
        await sayHello(again, [{ bot_id: BOT_DEVELOPER, name: "Developer" }]);
        expect(await storedDeviceIds()).toEqual([ID_A, ID_B].sort());
        expect(await storedBotIds(ID_A)).toEqual([BOT_DEVELOPER]);
      } finally {
        again.close();
        await again.closed;
      }
    });
  });

  it("never removes a connected device, however old its last_seen", async () => {
    await withDeviceB(async () => {
      const a = await connectDevice();
      try {
        await sayHello(a);
        await lastSeenMinutesAgo(ID_A, 11);
        const devices = (await adminCall("list_devices")).devices as Record<string, unknown>[];
        expect(devices.find((row) => row.device_id === ID_A)).toMatchObject({ connected: true });
        expect(await storedDeviceIds()).toContain(ID_A);
      } finally {
        a.close();
        await a.closed;
      }
    });
  });
});

describe("list_bots and send_message judge the same bot list", () => {
  it("refuses a bot the daemon no longer reports, and removes it from the list", async () => {
    const a = await connectDevice();
    try {
      await sayHello(a);
      // Orca deleted Reviewer: the daemon's re-read no longer has it.
      a.answerRefreshWith([{ bot_id: BOT_DEVELOPER, name: "Developer" }]);

      const listed = await callTool("list_bots", { device_id: ID_A });
      expect((listed.bots as Record<string, unknown>[]).map((bot) => bot.bot_id)).toEqual([
        BOT_DEVELOPER,
      ]);
      expect(await storedBotIds(ID_A)).toEqual([BOT_DEVELOPER]);

      expect(
        await callTool("send_message", { bot_id: BOT_REVIEWER, body: "deleted bot" }),
      ).toMatchObject({ error: { code: "unknown_bot", status: 404 } });
      expect(
        await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "still there" }),
      ).toMatchObject({ accepted: true });
    } finally {
      a.close();
      await a.closed;
    }
  });

  it("keeps a silent daemon's last list sendable and listed, both as stale", async () => {
    const a = await connectDevice();
    try {
      await sayHello(a);
      // No answer to bots_refresh: the stored list is the one both tools use.
      const listed = await callTool("list_bots", { device_id: ID_A });
      expect(firstDeviceStale(listed)).toMatchObject({ stale: true });
      expect(listed.bots).toHaveLength(DEFAULT_BOTS.length);
      expect(
        await callTool("send_message", { bot_id: BOT_REVIEWER, body: "stale but known" }),
      ).toMatchObject({ accepted: true });
    } finally {
      a.close();
      await a.closed;
    }
  });
});

function firstDeviceStale(listed: Record<string, unknown>): Record<string, unknown> {
  return (listed.devices as Record<string, unknown>[])[0]!;
}
