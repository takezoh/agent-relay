/**
 * Device tools, pure core (router/core/tools.ts): the checks on a declared tool
 * list, on call_device_tool arguments, and the mapping of what a device answers.
 */

import { describe, expect, it } from "vitest";

import {
  CALLER_MARGIN_SECONDS,
  callerWaitSeconds,
  deviceFailure,
  findTool,
  MAX_TOOL_BYTES,
  MAX_TOOL_LIST_BYTES,
  MAX_TOOLS,
  parseToolList,
  resultTooLarge,
  validateCallInput,
} from "../src/router/core/tools.js";

const tool = (name: string, extra: Record<string, unknown> = {}) => ({
  name,
  description: `${name} tool`,
  inputSchema: { type: "object" },
  ...extra,
});

describe("declared tool lists", () => {
  it("keeps valid entries in order, with every field as the device wrote it", () => {
    const own = tool("build_status", { title: "Build", outputSchema: { type: "object" }, "x-owner": { team: "ci" } });
    const { tools, skipped } = parseToolList([own, tool("deploy.v2")]);
    expect(skipped).toBe(0);
    expect(tools).toEqual([own, tool("deploy.v2")]);
  });

  it("reads a missing or non-array list as no tools", () => {
    expect(parseToolList(undefined)).toEqual({ tools: [], skipped: 0 });
    expect(parseToolList({ name: "x" })).toEqual({ tools: [], skipped: 0 });
  });

  it("drops and counts entries without a valid name or an object inputSchema", () => {
    const { tools, skipped } = parseToolList([
      "build_status",
      null,
      { inputSchema: { type: "object" } },
      { name: "has space", inputSchema: {} },
      { name: "a".repeat(129), inputSchema: {} },
      { name: "no_schema" },
      { name: "array_schema", inputSchema: [] },
      tool("ok"),
    ]);
    expect(tools.map((entry) => entry.name)).toEqual(["ok"]);
    expect(skipped).toBe(7);
  });

  it("drops an entry larger than 32 KiB", () => {
    const big = tool("big", { description: "x".repeat(MAX_TOOL_BYTES) });
    const { tools, skipped } = parseToolList([big, tool("small")]);
    expect(tools.map((entry) => entry.name)).toEqual(["small"]);
    expect(skipped).toBe(1);
  });

  it("drops every entry of a name declared twice, so no copy is picked silently", () => {
    const { tools, skipped } = parseToolList([tool("dup"), tool("keep"), tool("dup", { description: "other" })]);
    expect(tools.map((entry) => entry.name)).toEqual(["keep"]);
    expect(skipped).toBe(2);
  });

  it("keeps the first 100 entries and counts the rest", () => {
    const many = Array.from({ length: MAX_TOOLS + 3 }, (_, i) => tool(`t${i}`));
    const { tools, skipped } = parseToolList(many);
    expect(tools).toHaveLength(MAX_TOOLS);
    expect(tools[MAX_TOOLS - 1]?.name).toBe(`t${MAX_TOOLS - 1}`);
    expect(skipped).toBe(3);
  });

  it("stops at 256 KiB in total, in the device's order", () => {
    const entry = (i: number) => tool(`t${i}`, { description: "x".repeat(30 * 1024) });
    const { tools, skipped } = parseToolList(Array.from({ length: 10 }, (_, i) => entry(i)));
    const kept = tools.reduce((sum, t) => sum + new TextEncoder().encode(JSON.stringify(t)).length, 0);
    expect(kept).toBeLessThanOrEqual(MAX_TOOL_LIST_BYTES);
    expect(tools.length).toBe(8);
    expect(skipped).toBe(2);
    expect(tools.map((t) => t.name)).toEqual(["t0", "t1", "t2", "t3", "t4", "t5", "t6", "t7"]);
  });

  it("finds a tool by its exact name", () => {
    const list = [tool("a"), tool("b")];
    expect(findTool(list, "b")?.name).toBe("b");
    expect(findTool(list, "B")).toBeNull();
  });
});

describe("call_device_tool arguments", () => {
  it("fills the defaults", () => {
    const parsed = validateCallInput({ device: "ws:abc:host", tool: "build_status" });
    expect(parsed).toEqual({
      ok: true,
      value: { device: "ws:abc:host", tool: "build_status", arguments: {}, timeoutSeconds: 30 },
    });
  });

  it("keeps arguments, timeout and request_id", () => {
    const parsed = validateCallInput({
      device: "cf:slack",
      tool: "subscribe",
      arguments: { channel: "#ci" },
      timeout_seconds: 120,
      request_id: "retry-1",
    });
    expect(parsed).toEqual({
      ok: true,
      value: { device: "cf:slack", tool: "subscribe", arguments: { channel: "#ci" }, timeoutSeconds: 120, requestId: "retry-1" },
    });
  });

  it.each([
    [{ tool: "x" }, "invalid_device", 400],
    [{ device: "has space", tool: "x" }, "invalid_device", 400],
    [{ device: "d" }, "invalid_tool", 400],
    [{ device: "d", tool: "bad name" }, "invalid_tool", 400],
    [{ device: "d", tool: "x", arguments: [] }, "invalid_arguments", 400],
    [{ device: "d", tool: "x", arguments: "{}" }, "invalid_arguments", 400],
    [{ device: "d", tool: "x", timeout_seconds: 0 }, "invalid_timeout", 400],
    [{ device: "d", tool: "x", timeout_seconds: 121 }, "invalid_timeout", 400],
    [{ device: "d", tool: "x", timeout_seconds: 1.5 }, "invalid_timeout", 400],
    [{ device: "d", tool: "x", request_id: "" }, "invalid_request_id", 400],
    [{ device: "d", tool: "x", request_id: "r".repeat(129) }, "invalid_request_id", 400],
  ])("refuses %j with %s", (args, code, status) => {
    expect(validateCallInput(args as Record<string, unknown>)).toMatchObject({ ok: false, code, status });
  });

  it("refuses arguments larger than 64 KiB", () => {
    const parsed = validateCallInput({ device: "d", tool: "x", arguments: { blob: "x".repeat(64 * 1024) } });
    expect(parsed).toMatchObject({ ok: false, code: "arguments_too_large", status: 413 });
  });

  it("gives the calling device the timeout plus a margin", () => {
    expect(callerWaitSeconds("call_device_tool", {}, 15)).toBe(30 + CALLER_MARGIN_SECONDS);
    expect(callerWaitSeconds("call_device_tool", { timeout_seconds: 90 }, 15)).toBe(90 + CALLER_MARGIN_SECONDS);
    // An invalid timeout is refused by the router at once; the wait does not matter.
    expect(callerWaitSeconds("call_device_tool", { timeout_seconds: "x" }, 15)).toBe(30 + CALLER_MARGIN_SECONDS);
    expect(callerWaitSeconds("list_agents", { timeout_seconds: 90 }, 15)).toBe(15);
  });
});

describe("what a device answers", () => {
  it("passes the four device codes through with their status", () => {
    expect(deviceFailure({ code: "unknown_tool", message: "gone" })).toEqual({ code: "unknown_tool", message: "gone", status: 404 });
    expect(deviceFailure({ code: "invalid_arguments", message: "m" }).status).toBe(400);
    expect(deviceFailure({ code: "forbidden", message: "m" }).status).toBe(403);
    expect(deviceFailure({ code: "busy", message: "m" }).status).toBe(503);
  });

  it("folds any other device code into tool_failed and keeps it in the message", () => {
    expect(deviceFailure({ code: "boom", message: "it broke" })).toEqual({
      code: "tool_failed",
      message: "The device failed the call (boom): it broke",
      status: 502,
    });
  });

  it("measures a result as JSON against 256 KiB", () => {
    expect(resultTooLarge({ content: [{ type: "text", text: "ok" }] })).toBe(false);
    expect(resultTooLarge({ blob: "x".repeat(256 * 1024) })).toBe(true);
  });
});
