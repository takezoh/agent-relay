import { describe, expect, it } from "vitest";

import { clampObservedAt } from "../src/core/discovery.js";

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
