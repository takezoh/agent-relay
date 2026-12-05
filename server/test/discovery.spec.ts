/**
 * Bot snapshot observation time (protocol/README §snapshot の観測時刻).
 *
 * The snapshot carries when the daemon read `orca bot list --json`, and only
 * hello (connect/reconnect) and an explicit `bots_refresh` update it. A hello
 * that claims no observation must not replace a good snapshot with an empty
 * one: that is how a failed `bot list` on reconnect used to erase the list.
 */

import { reset } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import { callTool, connectDevice, deviceIdFor, sayHello } from "./helpers.js";

/** Poll until `probe` returns a value (the frame and the MCP call are async). */
async function waitFor<T>(probe: () => Promise<T | null>): Promise<T> {
  for (let attempt = 0; attempt < 50; attempt += 1) {
    const value = await probe();
    if (value !== null) return value;
    await new Promise((resolve) => setTimeout(resolve, 20));
  }
  throw new Error("condition was not met within 1s");
}

beforeEach(async () => {
  await reset();
});

describe("observed_at", () => {
  it("records when the daemon read the bot list", async () => {
    // A minute ago, so the router never clamps it to "now" (a future claim is
    // clamped — next test).
    const observedAt = new Date(Date.now() - 60_000).toISOString();
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, observedAt);

      const bots = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(bots.observed_at).toBe(observedAt);
      const [bot] = bots.bots as Record<string, unknown>[];
      expect(bot!.observed_at).toBe(observedAt);

      const devices = await callTool("list_devices");
      expect((devices.devices as Record<string, unknown>[])[0]?.observed_at).toBe(observedAt);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("keeps the stored snapshot when a hello claims no observation", async () => {
    const observedAt = new Date(Date.now() - 60_000).toISOString();
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, observedAt);
      const before = (await callTool("list_bots", { device_id: deviceIdFor() })).bots as Record<
        string,
        unknown
      >[];
      expect(before).toHaveLength(2);

      // A reconnect where `orca bot list` failed: the daemon sends an empty
      // list and no observed_at. Nothing may be overwritten.
      await sayHello(device, [], undefined, null);
      const after = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(after.bots).toHaveLength(2);
      expect(after.observed_at).toBe(observedAt);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("stores a snapshot the daemon sends on request", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device, undefined, undefined, new Date(Date.now() - 120_000).toISOString());
      const before = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(before.bots).toHaveLength(2);

      device.send({
        type: "bots_snapshot",
        observed_at: new Date(Date.now() - 1000).toISOString(),
        bots: [{ bot_id: "11111111-2222-3333-4444-555555555555", name: "Only" }],
      });
      const after = await waitFor(async () => {
        const listed = await callTool("list_bots", { device_id: deviceIdFor() });
        return (listed.bots as Record<string, unknown>[]).length === 1 ? listed : null;
      });
      expect((after.bots as Record<string, unknown>[])[0]?.name).toBe("Only");
      expect(Date.parse(String(after.observed_at))).toBeGreaterThan(
        Date.parse(String(before.observed_at)),
      );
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
      const observedAt = Date.parse(String(bots.observed_at));
      expect(Number.isNaN(observedAt)).toBe(false);
      expect(observedAt).toBeLessThanOrEqual(Date.now() + 1000);
    } finally {
      device.close();
      await device.closed;
    }
  });
});
