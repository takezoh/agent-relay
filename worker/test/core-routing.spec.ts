import { describe, expect, it } from "vitest";

import { healthBody, matchRoute, normalisePath } from "../src/core/routing.js";

describe("http routing", () => {
  it("matches the three routes exactly", () => {
    expect(matchRoute({ method: "GET", path: "/healthz" })).toEqual({
      kind: "health",
      path: "/healthz",
    });
    expect(matchRoute({ method: "POST", path: "/mcp" })).toEqual({ kind: "mcp", path: "/mcp" });
    expect(matchRoute({ method: "GET", path: "/ws/device" })).toEqual({
      kind: "device-ws",
      path: "/ws/device",
    });
  });

  it("normalises trailing slashes, double slashes and query strings", () => {
    expect(normalisePath("/mcp/")).toBe("/mcp");
    expect(normalisePath("//mcp//")).toBe("/mcp");
    expect(normalisePath("/mcp?x=1#y")).toBe("/mcp");
    expect(normalisePath("mcp")).toBe("/mcp");
    expect(normalisePath("")).toBe("/");
  });

  it("refuses a wrong method with 405 and an unknown path with 404", () => {
    const wrongMethod = matchRoute({ method: "GET", path: "/mcp" });
    expect(wrongMethod.kind).toBe("error");
    if (wrongMethod.kind === "error") {
      expect(wrongMethod.status).toBe(405);
      expect(wrongMethod.code).toBe("method_not_allowed");
    }
    const unknown = matchRoute({ method: "POST", path: "/admin" });
    expect(unknown.kind).toBe("error");
    if (unknown.kind === "error") expect(unknown.status).toBe(404);
  });

  it("refuses an over-long path", () => {
    const result = matchRoute({ method: "GET", path: `/${"a".repeat(600)}` });
    expect(result.kind).toBe("error");
    if (result.kind === "error") expect(result.status).toBe(414);
  });

  it("pins the health payload shape", () => {
    expect(
      healthBody({ version: "0.2.0", now: "2026-12-06T00:00:00.000Z", deviceAuthMode: "reject" }),
    ).toEqual({
      ok: true,
      service: "muse-bridge-worker",
      version: "0.2.0",
      deviceAuth: "reject",
      now: "2026-12-06T00:00:00.000Z",
    });
  });
});
