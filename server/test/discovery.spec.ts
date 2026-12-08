/**
 * Bot discovery contract: observed_at, stale, and the on-demand re-read
 * (protocol/README §Bot snapshot observation time / §`list_bots` staleness and refresh).
 *
 * The snapshot carries when the daemon read `orca bot list --json`; only hello
 * (connect/reconnect) and an explicit refresh update it. `stale` says the list
 * may be outdated — an offline device must never be reported as fresh, and a
 * failed re-read must make the snapshot stale instead of silently serving it.
 */

import { reset } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  callTool,
  connectDevice,
  deviceIdFor,
  sayHello,
  type OpenedSocket,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

const MINUTE_AGO = () => new Date(Date.now() - 60_000).toISOString();

/** Poll until `probe` returns a value (the frame and the MCP call are async). */
async function waitFor<T>(probe: () => Promise<T | null>): Promise<T> {
  for (let attempt = 0; attempt < 100; attempt += 1) {
    const value = await probe();
    if (value !== null) return value;
    await new Promise((resolve) => setTimeout(resolve, 20));
  }
  throw new Error("condition was not met within 2s");
}

function firstBot(listed: Record<string, unknown>): Record<string, unknown> {
  return (listed.bots as Record<string, unknown>[])[0]!;
}

function firstDevice(listed: Record<string, unknown>): Record<string, unknown> {
  return (listed.devices as Record<string, unknown>[])[0]!;
}

async function withDevice(body: (device: OpenedSocket) => Promise<void>): Promise<void> {
  const device = await connectDevice();
  try {
    await sayHello(device);
    await body(device);
  } finally {
    device.close();
    await device.closed;
  }
}

describe("observed_at", () => {
  it("records when the daemon read the bot list", async () => {
    // A minute ago, so the router never clamps it to "now" (a future claim is
    // clamped — last test in this block).
    const observedAt = MINUTE_AGO();
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, observedAt);

      const bots = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(firstDevice(bots).observed_at).toBe(observedAt);
      expect(firstBot(bots).observed_at).toBe(observedAt);

      const devices = await callTool("list_devices");
      expect(firstDevice(devices).observed_at).toBe(observedAt);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("keeps the stored snapshot when a hello claims no observation", async () => {
    const observedAt = MINUTE_AGO();
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, observedAt);
      const before = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(before.bots).toHaveLength(2);

      // A reconnect where `orca bot list` failed: the daemon sends an empty
      // list and no observed_at. Nothing may be overwritten.
      await sayHello(device, [], undefined, null);
      const after = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(after.bots).toHaveLength(2);
      expect(firstDevice(after).observed_at).toBe(observedAt);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("stores an unsolicited snapshot; a silent re-read leaves it in place, stale", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, new Date(Date.now() - 120_000).toISOString());
      const observedAt = new Date(Date.now() - 1000).toISOString();
      device.send({
        type: "bots_snapshot",
        observed_at: observedAt,
        bots: [{ bot_id: "11111111-2222-3333-4444-555555555555", name: "Only" }],
      });
      // This socket never answers bots_refresh, so each list_bots waits the
      // test limit (1s) and then reports the stored snapshot as stale.
      const after = await waitFor(async () => {
        const listed = await callTool("list_bots", { device_id: deviceIdFor() });
        return (listed.bots as Record<string, unknown>[]).length === 1 ? listed : null;
      });
      expect(firstBot(after).name).toBe("Only");
      expect(firstDevice(after).observed_at).toBe(observedAt);
      expect(firstDevice(after).stale).toBe(true);
      expect(firstDevice(after).stale_reasons).toEqual(["refresh_failed"]);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("clamps a snapshot claimed in the future to the router's now", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, "2999-01-01T00:00:00Z");
      const bots = await callTool("list_bots", { device_id: deviceIdFor() });
      const observedAt = Date.parse(String(firstDevice(bots).observed_at));
      expect(Number.isNaN(observedAt)).toBe(false);
      expect(observedAt).toBeLessThanOrEqual(Date.now() + 1000);
    } finally {
      device.close();
      await device.closed;
    }
  });
});

describe("stale", () => {
  it("never reports an offline device's snapshot as fresh (C-3)", async () => {
    const device = await connectDevice();
    await sayHello(device);
    expect((await callTool("list_bots")).devices).toHaveLength(1);

    device.close();
    await device.closed;

    // Omitted device_id still lists a device that holds a snapshot.
    const bots = await callTool("list_bots");
    const row = firstDevice(bots);
    expect(row).toMatchObject({ connected: false, stale: true });
    expect(row.stale_reasons).toContain("offline");
    // Every entry carries it too: a bot list is never "fresh" because it exists.
    for (const bot of bots.bots as Record<string, unknown>[]) {
      expect(bot.stale).toBe(true);
    }

    const devices = await callTool("list_devices");
    expect(firstDevice(devices)).toMatchObject({ connected: false, stale: true });
  });

  it("calls a connected device stale once its snapshot is older than the TTL", async () => {
    // connected and stale are independent: this device is on the socket but
    // its bot list was read 20 minutes ago (TTL is 15 minutes by default).
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, new Date(Date.now() - 20 * 60_000).toISOString());
      const devices = await callTool("list_devices");
      const row = firstDevice(devices);
      expect(row).toMatchObject({ connected: true, stale: true });
      expect(row.stale_reasons).toContain("ttl_exceeded");
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("does not list a device it neither sees connected nor has a snapshot for", async () => {
    const device = await connectDevice();
    // A hello that claims no observation leaves no snapshot behind.
    await sayHello(device, [], undefined, null);
    device.close();
    await device.closed;

    expect((await callTool("list_bots")).devices).toEqual([]);
  });
});

describe("refresh", () => {
  it("waits for the re-read and answers with the new snapshot", async () => {
    await withDevice(async (device) => {
      const pending = callTool("list_bots", { device_id: deviceIdFor() });
      const request = await device.nextNewFrame((frame) => frame.type === "bots_refresh");
      expect(request.type).toBe("bots_refresh");
      device.send({
        type: "bots_snapshot",
        observed_at: new Date().toISOString(),
        bots: [{ bot_id: "11111111-2222-3333-4444-555555555555", name: "Fresh" }],
      });

      const listed = await pending;
      const names = (listed.bots as Record<string, unknown>[]).map((bot) => bot.name);
      expect(names).toEqual(["Fresh"]);
      expect(firstDevice(listed)).toMatchObject({ connected: true, stale: false });
    });
  });

  it("reports stale when the re-read fails, and remembers the failure", async () => {
    await withDevice(async (device) => {
      const pending = callTool("list_bots", { device_id: deviceIdFor(), refresh: true });
      await device.nextNewFrame((frame) => frame.type === "bots_refresh");
      device.send({
        type: "bots_refresh_failed",
        code: "cli_timeout",
        reason: "orca bot list timed out after 120s",
      });

      const listed = await pending;
      const row = firstDevice(listed);
      expect(row).toMatchObject({ connected: true, stale: true });
      expect(row.stale_reasons).toContain("refresh_failed");
      expect(String(row.last_refresh_error)).toContain("cli_timeout");
      // The old snapshot is still served — marked, not silently dropped.
      expect(listed.bots).toHaveLength(2);

      // A later call without refresh still knows the last re-read failed.
      const later = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(firstDevice(later)).toMatchObject({ stale: true });
      expect(firstDevice(later).stale_reasons).toContain("refresh_failed");
    });
  });

  it("answers stale when the re-read does not arrive within the limit", async () => {
    // The test bindings shorten the wait to 1s (vitest.config.ts); production
    // uses RELAY_BOTS_REFRESH_TIMEOUT_SECONDS = 5.
    const device = await connectDevice();
    try {
      await sayHello(device);
      const started = Date.now();
      const listed = await callTool("list_bots", { device_id: deviceIdFor(), refresh: true });
      // Bounded: it waited for the answer, then gave up instead of hanging.
      const waited = Date.now() - started;
      expect(waited).toBeGreaterThanOrEqual(900);
      expect(waited).toBeLessThan(3000);
      const row = firstDevice(listed);
      expect(row).toMatchObject({ connected: true, stale: true });
      expect(String(row.last_refresh_error)).toContain("refresh_timeout");
      expect(listed.bots).toHaveLength(2);

      // The unanswered request is not persisted: the next call asks again.
      // ...and a later call re-reads again: once the daemon answers, it is fresh.
      device.answerRefreshWith([{ bot_id: BOT_DEVELOPER, name: "Developer" }]);
      const later = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(firstDevice(later).stale).toBe(false);
      expect(later.bots).toHaveLength(1);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("does not ask a device that is offline", async () => {
    const device = await connectDevice();
    await sayHello(device);
    device.close();
    await device.closed;

    const listed = await callTool("list_bots", { refresh: true });
    expect(firstDevice(listed)).toMatchObject({ connected: false, stale: true });
    expect(firstDevice(listed).stale_reasons).toContain("offline");
  });
});

describe("device_id optional", () => {
  it("lists every visible device and echoes device_id only when asked", async () => {
    await withDevice(async () => {
      const all = await callTool("list_bots");
      expect(all.device_id).toBeNull();
      expect((all.devices as Record<string, unknown>[]).map((row) => row.device_id)).toEqual([
        deviceIdFor(),
      ]);
      // Same rows as list_devices: one shape, so connected/stale cannot drift
      // (last_seen moves with every request, so compare the snapshot fields).
      const devices = await callTool("list_devices");
      const snapshotFields = (row: Record<string, unknown>) => ({
        device_id: row.device_id,
        name: row.name,
        platform: row.platform,
        connected: row.connected,
        observed_at: row.observed_at,
        stale: row.stale,
        stale_reasons: row.stale_reasons,
        last_refresh_error: row.last_refresh_error,
      });
      expect(snapshotFields(firstDevice(all))).toEqual(snapshotFields(firstDevice(devices)));
      expect(Object.keys(firstDevice(all)).sort()).toEqual(
        Object.keys(firstDevice(devices)).sort(),
      );

      const one = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(one.device_id).toBe(deviceIdFor());
      expect((one.bots as Record<string, unknown>[])[0]?.device_id).toBe(deviceIdFor());
      expect((one.bots as Record<string, unknown>[])[0]?.bot_id).toBe(BOT_DEVELOPER);
    });
  });
});
