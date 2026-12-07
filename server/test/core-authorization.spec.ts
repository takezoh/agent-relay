import { describe, expect, it } from "vitest";

import {
  canSeeBot,
  canSeeDevice,
  canSeeMessage,
  matchesAccessAllowlist,
  resolveDeviceScope,
  resolveBotRecipient,
  resolveSendTarget,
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

describe("RELAY_MCP_ADMINS", () => {
  const serviceToken: Principal = {
    deviceId: "access:abc123.access",
    clientId: "abc123.access",
    via: "access-jwt",
  };
  const user: Principal = {
    deviceId: "access:<owner-email>",
    clientId: "<owner-email>",
    via: "access-jwt",
  };

  it("preserves client ID formats and legacy administrator casing", () => {
    const matches = (principal: Principal, entry: string) =>
      matchesAccessAllowlist(principal, entry, { legacyAdminClientIds: true });
    expect(matches(serviceToken, " ACCESS:ABC123.access , other@example.test ")).toBe(true);
    expect(matches(serviceToken, "abc123.access")).toBe(true);
    expect(matches(user, "ADMIN@EXAMPLE.TEST")).toBe(true);
    expect(matches(user, "access:abc123.access")).toBe(false);
    expect(matchesAccessAllowlist(serviceToken, "ABC123.access")).toBe(false);
  });

  it("rejects empty or malformed entries and stub identities", () => {
    for (const entry of [undefined, null, 42, "", " , ", "access:", "email:", "sub:", "access:abc 123"]) {
      expect(matchesAccessAllowlist(serviceToken, entry)).toBe(false);
    }
    expect(matchesAccessAllowlist({ ...serviceToken, via: "stub" }, "abc123.access")).toBe(false);
  });

  it("folds ASCII email case and compares the subject exactly", () => {
    const dcr = { ...user, clientId: "dcr", email: "ÄOwner@Example.test", subject: "Owner-ID" };
    expect(matchesAccessAllowlist(dcr, "email:Äowner@example.test")).toBe(true);
    expect(matchesAccessAllowlist(dcr, "email:äowner@example.test")).toBe(false);
    expect(matchesAccessAllowlist(dcr, "sub:owner-id, sub:Owner-ID")).toBe(true);
    expect(matchesAccessAllowlist(dcr, "sub:owner-id")).toBe(false);
    expect(matchesAccessAllowlist(dcr, "email:dcr, sub:dcr")).toBe(false);
  });

});

describe("admin scope", () => {
  const allDevices = ["stub:device-a", "stub:device-b"];

  it("gives an admin every device and a non-admin only its own", () => {
    const adminScope = resolveDeviceScope(principal, undefined, {
      admin: true,
      allDeviceIds: allDevices,
    });
    expect(adminScope).toEqual({ ok: true, deviceIds: allDevices });
    expect(resolveDeviceScope(principal, "stub:device-b", { admin: true, allDeviceIds: allDevices })).toEqual(
      { ok: true, deviceIds: ["stub:device-b"] },
    );
    expect(resolveDeviceScope(principal, "stub:device-b")).toMatchObject({
      ok: false,
      code: "device_not_visible",
      status: 403,
    });
  });

  it("resolves the admin's bot on another device", () => {
    const bots = [bot("stub:device-b", BOT_B)];
    const resolved = resolveBotRecipient({ principal, bots, botId: BOT_B, admin: true });
    expect(resolved.ok).toBe(true);
  });

  it("keeps send_message on the caller's device for a non-admin", () => {
    const target = resolveSendTarget({
      principal,
      admin: false,
      requested: "stub:device-b",
      knownDeviceIds: allDevices,
    });
    expect(target).toEqual({ ok: true, deviceId: "stub:device-a" });
  });

  it("lets an admin name a device, and resolves only when exactly one is registered", () => {
    expect(
      resolveSendTarget({ principal, admin: true, requested: "stub:device-b", knownDeviceIds: allDevices }),
    ).toEqual({ ok: true, deviceId: "stub:device-b" });

    const single = resolveSendTarget({
      principal,
      admin: true,
      requested: undefined,
      knownDeviceIds: ["stub:device-b"],
    });
    expect(single).toEqual({ ok: true, deviceId: "stub:device-b" });

    const ambiguous = resolveSendTarget({
      principal,
      admin: true,
      requested: undefined,
      knownDeviceIds: allDevices,
    });
    expect(ambiguous).toMatchObject({ ok: false, code: "ambiguous_device", status: 400 });

    const none = resolveSendTarget({ principal, admin: true, requested: "", knownDeviceIds: [] });
    expect(none).toMatchObject({ ok: false, code: "no_device", status: 400 });

    const wrongType = resolveSendTarget({ principal, admin: true, requested: 7, knownDeviceIds: allDevices });
    expect(wrongType).toMatchObject({ ok: false, code: "invalid_device_id", status: 400 });
  });
});
