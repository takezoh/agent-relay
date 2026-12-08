import { describe, expect, it } from "vitest";

import { expiredDeviceIds, isDeviceLive } from "../src/core/presence.js";

// Pure boundary tests for the one presence rule (core/presence.ts). Every read
// path and the sweep call this function, so the boundary is pinned here.
const NOW = "2026-12-08T10:00:00.000Z";
const ago = (ms: number) => new Date(Date.parse(NOW) - ms).toISOString();
const GRACE = 600; // seconds
const LIVE = (lastSeenMsAgo: number, connected = false) =>
  isDeviceLive({ connected, lastSeen: ago(lastSeenMsAgo), now: NOW, graceSeconds: GRACE });

describe("isDeviceLive", () => {
  it("is always live while a socket is open, however old last_seen is", () => {
    expect(LIVE(60 * 60 * 1000 * 24, true)).toBe(true);
  });

  it("is live up to and including the grace, and not one millisecond later", () => {
    expect(LIVE(GRACE * 1000 - 1)).toBe(true); // just before
    expect(LIVE(GRACE * 1000)).toBe(true); // exactly at the grace: still live
    expect(LIVE(GRACE * 1000 + 1)).toBe(false); // just after
  });

  it("is not live once offline past the grace", () => {
    expect(LIVE(11 * 60 * 1000)).toBe(false);
  });

  it("is live again as soon as the device reconnects, even after the grace passed", () => {
    expect(LIVE(11 * 60 * 1000)).toBe(false);
    expect(LIVE(11 * 60 * 1000, true)).toBe(true);
  });

  it("treats a zero grace as live only at the same instant", () => {
    const zero = (ms: number) =>
      isDeviceLive({ connected: false, lastSeen: ago(ms), now: NOW, graceSeconds: 0 });
    expect(zero(0)).toBe(true);
    expect(zero(1)).toBe(false);
  });

  it("never treats an unreadable last_seen as live", () => {
    expect(
      isDeviceLive({ connected: false, lastSeen: "not a time", now: NOW, graceSeconds: GRACE }),
    ).toBe(false);
  });
});

describe("expiredDeviceIds", () => {
  it("returns only offline devices past the grace", () => {
    const devices = [
      { device_id: "a-connected-old", last_seen: ago(3_600_000) },
      { device_id: "b-offline-inside", last_seen: ago(540_000) },
      { device_id: "c-offline-past", last_seen: ago(660_000) },
      { device_id: "d-offline-boundary", last_seen: ago(GRACE * 1000) },
    ];
    const connected = new Set(["a-connected-old"]);
    expect(expiredDeviceIds(devices, (id) => connected.has(id), NOW, GRACE)).toEqual([
      "c-offline-past",
    ]);
  });
});
