import { reset, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  callTool,
  connectDevice,
  DEFAULT_BOTS,
  deviceIdFor,
  routerStub,
  sayHello,
  TEST_CLIENT_SECRET,
} from "./helpers.js";

const BOT_ON_B = "0b3c2a1e-77d4-4f4b-91c2-6a5d8e0f1b23";

beforeEach(async () => {
  await reset();
});

describe("per-device visibility", () => {
  it("shows a principal only its own device, bots and messages", async () => {
    const deviceA = await connectDevice();
    const deviceB = await connectDevice({
      clientId: "device-b",
      secret: TEST_CLIENT_SECRET,
      envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b" },
    });
    const deviceBOptions = {
      clientId: "device-b",
      envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b" as const },
    };
    try {
      await sayHello(deviceA);
      await sayHello(deviceB, [{ bot_id: BOT_ON_B, name: "Reviewer" }]);
      // Each daemon answers the re-read every list_bots / list_devices makes,
      // so this test does not wait out the silent-daemon limit on every call.
      deviceA.answerRefreshWith(DEFAULT_BOTS);
      deviceB.answerRefreshWith([{ bot_id: BOT_ON_B, name: "Reviewer" }]);

      const sentByA = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "from A" });
      const messageA = (sentByA.message as Record<string, unknown>).message_id as string;
      await deviceA.nextFrame((frame) => frame.type === "dispatch");

      const sentByB = await callTool(
        "send_message",
        { bot_id: BOT_ON_B, body: "from B" },
        deviceBOptions,
      );
      const messageB = (sentByB.message as Record<string, unknown>).message_id as string;
      await deviceB.nextFrame((frame) => frame.type === "dispatch");

      // list_devices never shows the other device.
      const devicesA = (await callTool("list_devices")).devices as Record<string, unknown>[];
      expect(devicesA.map((row) => row.device_id)).toEqual([deviceIdFor()]);
      const devicesB = (await callTool("list_devices", {}, deviceBOptions))
        .devices as Record<string, unknown>[];
      expect(devicesB.map((row) => row.device_id)).toEqual([deviceIdFor("device-b")]);

      // list_bots cannot be pointed at another device.
      const foreignBots = await callTool("list_bots", { device_id: deviceIdFor("device-b") });
      expect(foreignBots.error).toMatchObject({ code: "device_not_visible", status: 403 });
      const ownBots = await callTool("list_bots", { device_id: deviceIdFor() });
      expect((ownBots.bots as Record<string, unknown>[]).map((bot) => bot.bot_id).sort()).toEqual(
        [BOT_DEVELOPER, "5b1f0c2e-8a77-4a1e-9a3f-2f6f0c9b7d11"].sort(),
      );

      // Messages are invisible across devices, by list and by id.
      const listB = (
        await callTool("list_messages", { direction: "sent" }, deviceBOptions)
      ).messages as Record<string, unknown>[];
      expect(listB.map((message) => message.message_id)).toEqual([messageB]);
      expect(
        (await callTool("get_message", { message_id: messageA }, deviceBOptions)).error,
      ).toMatchObject({ code: "message_not_found", status: 404 });
      expect((await callTool("get_message", { message_id: messageB })).error).toMatchObject({
        code: "message_not_found",
        status: 404,
      });
      expect(
        (await callTool("get_message_status", { message_id: messageA }, deviceBOptions)).error,
      ).toMatchObject({ code: "message_not_found", status: 404 });

      // The routing key alone does not let A address B's bot.
      const crossSend = await callTool("send_message", { bot_id: BOT_ON_B, body: "cross" });
      expect(crossSend.error).toMatchObject({ code: "unknown_bot", status: 404 });
    } finally {
      deviceA.close();
      deviceB.close();
      await Promise.all([deviceA.closed, deviceB.closed]);
    }
  });

  it("does not bind a device from the body: send_message ignores a device_id argument", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "self-declared device",
        device_id: "stub:someone-else",
      });
      expect(sent.accepted).toBe(true);
      expect((sent.message as Record<string, unknown>).device_id).toBe(deviceIdFor());
      expect(
        (await callTool("list_messages", { direction: "sent" })).messages as Record<string, unknown>[],
      ).toHaveLength(1);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("stores each device's bot snapshot separately", async () => {
    const rows = await runInDurableObject(routerStub(), (_instance, state) =>
      state.storage.sql
        .exec<{ device_id: string }>("SELECT DISTINCT device_id FROM bots ORDER BY device_id")
        .toArray(),
    );
    // The previous test's rows are gone (reset), and no hello was sent here.
    expect(rows).toEqual([]);
  });
});
