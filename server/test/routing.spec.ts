import { describe, expect, it } from "vitest";

import { healthBody, matchRoute, normalisePath } from "../src/edge/routing.js";

describe("http routing", () => {
  it("matches the health, device and MCP routes", () => {
    expect(matchRoute({ method: "GET", path: "/healthz" })).toEqual({ kind: "health" });
    expect(matchRoute({ method: "GET", path: "/device/ws" })).toEqual({ kind: "device-ws" });
    expect(matchRoute({ method: "POST", path: "/device/webhook" })).toEqual({ kind: "device-webhook" });
    expect(matchRoute({ method: "GET", path: "/device/webhook" })).toMatchObject({ kind: "error", status: 405 });
    expect(matchRoute({ method: "POST", path: "/muse/mcp/" })).toEqual({ kind: "dedicated-mcp", device: "muse" });
  });

  it("retires the generic /mcp route", () => {
    for (const path of ["/mcp", "/mcp/", "/mcp/Muse", "/mcp/a/b", "/mcp/e2e"]) {
      expect(matchRoute({ method: "POST", path }), path).toMatchObject({ kind: "error", status: 404, code: "not_found" });
    }
  });

  it("normalises trailing slashes, double slashes and query strings", () => {
    expect(normalisePath("/mcp/e2e/")).toBe("/mcp/e2e");
    expect(normalisePath("//mcp//e2e")).toBe("/mcp/e2e");
    expect(normalisePath("/mcp/e2e?x=1#y")).toBe("/mcp/e2e");
    expect(normalisePath("")).toBe("/");
  });

  it("refuses a wrong method with 405 and an unknown path with 404", () => {
    expect(matchRoute({ method: "GET", path: "/muse/mcp" })).toMatchObject({ status: 405, code: "method_not_allowed" });
    expect(matchRoute({ method: "POST", path: "/device/ws" })).toMatchObject({ status: 405 });
    expect(matchRoute({ method: "POST", path: "/admin" })).toMatchObject({ status: 404, code: "not_found" });
  });

  it("keeps no alias for the v1 device path and serves nothing else under /device/ yet", () => {
    for (const path of ["/ws/device", "/device", "/device/transfers", "/device/ws/x"]) {
      expect(matchRoute({ method: "GET", path }), path).toMatchObject({ kind: "error", status: 404, code: "not_found" });
    }
  });

  it("refuses an over-long path", () => {
    expect(matchRoute({ method: "GET", path: `/${"a".repeat(600)}` })).toMatchObject({ status: 414 });
  });

  it("pins the health payload shape", () => {
    expect(healthBody({ version: "0.3.0", now: "2026-12-06T00:00:00.000Z", deviceAuthMode: "reject" })).toEqual({
      ok: true,
      service: "relay-server",
      version: "0.3.0",
      deviceAuth: "reject",
      now: "2026-12-06T00:00:00.000Z",
    });
  });
});
