import { describe, expect, it } from "vitest";

import { clampObservedAt, snapshotStaleness } from "../src/core/discovery.js";

describe("observed_at clamping", () => {
  it("keeps a claim from the past untouched", () => {
    expect(clampObservedAt("2026-12-06T11:59:58Z", "2026-12-06T12:00:00.000Z")).toBe(
      "2026-12-06T11:59:58Z",
    );
  });

  it("clamps a claim from the future to the router's now", () => {
    // A daemon whose clock runs fast must not keep a snapshot fresh forever.
    expect(clampObservedAt("2999-01-01T00:00:00Z", "2026-12-06T12:00:00.000Z")).toBe(
      "2026-12-06T12:00:00.000Z",
    );
  });
});

describe("stale", () => {
  const NOW = "2026-12-06T12:00:00.000Z";
  const ago = (seconds: number) => new Date(Date.parse(NOW) - seconds * 1000).toISOString();

  const facts = (overrides: Partial<Parameters<typeof snapshotStaleness>[0]> = {}) => ({
    observedAt: ago(60),
    connected: true,
    now: NOW,
    staleSeconds: 900,
    lastRefreshError: null,
    ...overrides,
  });

  it("trusts a fresh snapshot on a connected device", () => {
    expect(snapshotStaleness(facts())).toEqual({ stale: false, reasons: [] });
  });

  it("never trusts an offline device's snapshot", () => {
    const result = snapshotStaleness(facts({ connected: false }));
    expect(result.stale).toBe(true);
    expect(result.reasons).toContain("offline");
  });

  it("does not trust a snapshot older than the TTL, even while connected", () => {
    const result = snapshotStaleness(facts({ observedAt: ago(901) }));
    expect(result).toEqual({ stale: true, reasons: ["ttl_exceeded"] });
    // Exactly at the TTL is still inside it: the limit is exclusive.
    expect(snapshotStaleness(facts({ observedAt: ago(900) })).stale).toBe(false);
  });

  it("reports a failed re-read and a snapshot that was never observed", () => {
    expect(snapshotStaleness(facts({ lastRefreshError: "cli_timeout: boom" }))).toEqual({
      stale: true,
      reasons: ["refresh_failed"],
    });
    expect(snapshotStaleness(facts({ observedAt: null }))).toEqual({
      stale: true,
      reasons: ["never_observed"],
    });
  });
});
