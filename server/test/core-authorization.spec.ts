import { describe, expect, it } from "vitest";

import {
  canSeeBot,
  canSeeDevice,
  canSeeMessage,
  resolveDeviceScope,
  resolveBotRecipient,
  visibleDeviceIds,
  type Principal,
} from "../src/core/authorization.js";

const BOT_A = "c915bfa1-c423-4deb-96f3-3552d45f0222";
const BOT_B = "5b1f0c2e-8a77-4a1e-9a3f-2f6f0c9b7d11";

const principal: Principal = {
  deviceId: "stub:device-a",
  clientId: "device-a",
  via: "stub",
};

const bot = (deviceId: string, botId: string) => ({
  device_id: deviceId,
  bot_id: botId,
  name: "Bot",
});

describe("principal scope", () => {
  it("sees exactly its own device", () => {
    expect(visibleDeviceIds(principal)).toEqual(["stub:device-a"]);
    expect(canSeeDevice(principal, "stub:device-a")).toBe(true);
    expect(canSeeDevice(principal, "stub:device-b")).toBe(false);
  });

  it("resolves the device_id argument without trusting it", () => {
    // Omitting device_id means every visible device, not a guessed one.
    expect(resolveDeviceScope(principal, undefined)).toEqual({
      ok: true,
      deviceIds: ["stub:device-a"],
    });
    expect(resolveDeviceScope(principal, "")).toEqual({ ok: true, deviceIds: ["stub:device-a"] });
    expect(resolveDeviceScope(principal, "stub:device-a")).toEqual({
      ok: true,
      deviceIds: ["stub:device-a"],
    });
    const foreign = resolveDeviceScope(principal, "stub:device-b");
    expect(foreign.ok).toBe(false);
    if (!foreign.ok) {
      expect(foreign.status).toBe(403);
      expect(foreign.code).toBe("device_not_visible");
    }
    const bad = resolveDeviceScope(principal, 42);
    expect(bad.ok).toBe(false);
    if (!bad.ok) expect(bad.status).toBe(400);
  });

  it("scopes bots and messages by device", () => {
    expect(canSeeBot(principal, bot("stub:device-a", BOT_A))).toBe(true);
    expect(canSeeBot(principal, bot("stub:device-b", BOT_B))).toBe(false);
    expect(canSeeMessage(principal, { device_id: "stub:device-a" })).toBe(true);
    expect(canSeeMessage(principal, { device_id: "stub:device-b" })).toBe(false);
  });
});

describe("destination resolution", () => {
  const bots = [bot("stub:device-a", BOT_A), bot("stub:device-b", BOT_B)];

  it("resolves a bot on the caller's device", () => {
    const resolved = resolveBotRecipient({ principal, bots, botId: BOT_A });
    expect(resolved.ok).toBe(true);
    if (resolved.ok) expect(resolved.bot.bot_id).toBe(BOT_A);
  });

  it("reports another device's bot as unknown (no existence oracle)", () => {
    const resolved = resolveBotRecipient({ principal, bots, botId: BOT_B });
    expect(resolved.ok).toBe(false);
    if (!resolved.ok) {
      expect(resolved.code).toBe("unknown_bot");
      expect(resolved.status).toBe(404);
    }
  });

  it("reports a missing bot as unknown", () => {
    const resolved = resolveBotRecipient({
      principal,
      bots,
      botId: "00000000-0000-4000-8000-000000000000",
    });
    expect(resolved.ok).toBe(false);
  });
});
