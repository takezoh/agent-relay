import { describe, expect, it } from "vitest";

import { callTool, mcp } from "./helpers.js";

describe("MCP Streamable HTTP surface", () => {
  it("serves /healthz without credentials", async () => {
    const { SELF } = await import("cloudflare:test");
    const response = await SELF.fetch("https://relay.test/healthz");
    expect(response.status).toBe(200);
    const body = (await response.json()) as Record<string, unknown>;
    expect(body.service).toBe("relay-server");
    expect(body.deviceAuth).toBe("stub");
  });

  it("initializes with the protocol version, tools capability and server info", async () => {
    const response = await mcp({ jsonrpc: "2.0", id: 1, method: "initialize" });
    expect(response.status).toBe(200);
    expect(response.body.result).toMatchObject({
      protocolVersion: "2025-06-18",
      capabilities: { tools: { listChanged: false } },
      serverInfo: { name: "agent-relay", version: "0.2.0" },
    });
  });

  it("lists the seven tools with object input schemas", async () => {
    const response = await mcp({ jsonrpc: "2.0", id: 2, method: "tools/list" });
    const tools = (response.body.result as { tools: Record<string, unknown>[] }).tools;
    expect(tools.map((tool) => tool.name).sort()).toEqual([
      "acknowledge",
      "get_message",
      "get_message_status",
      "list_bots",
      "list_devices",
      "list_messages",
      "send_message",
    ]);
    for (const tool of tools) {
      expect((tool.inputSchema as { type: string }).type, String(tool.name)).toBe("object");
      expect(tool.description, String(tool.name)).toBeTypeOf("string");
    }
  });

  it("answers ping and gives notifications no body", async () => {
    const ping = await mcp({ jsonrpc: "2.0", id: 3, method: "ping" });
    expect(ping.body).toEqual({ jsonrpc: "2.0", id: 3, result: {} });

    const notification = await mcp({ jsonrpc: "2.0", method: "notifications/initialized" });
    expect(notification.status).toBe(202);
    expect(notification.body).toEqual({});
  });

  it("reports unknown methods and unknown tools", async () => {
    const unknownMethod = await mcp({ jsonrpc: "2.0", id: 4, method: "resources/list" });
    expect((unknownMethod.body.error as { code: number }).code).toBe(-32601);

    const unknownTool = await callTool("no_such_tool");
    expect(unknownTool).toMatchObject({ error: { code: "unknown_tool", status: 400 } });
  });

  it("turns tool failures into MCP results with isError, not JSON-RPC errors", async () => {
    const response = await mcp({
      jsonrpc: "2.0",
      id: 5,
      method: "tools/call",
      params: { name: "send_message", arguments: { bot_id: "not-a-uuid", body: "x" } },
    });
    expect(response.body.error).toBeUndefined();
    const result = response.body.result as Record<string, unknown>;
    expect(result.isError).toBe(true);
    expect((result.structuredContent as { error: { code: string } }).error.code).toBe(
      "invalid_bot_id",
    );
    expect((result.content as { type: string; text: string }[])[0]?.type).toBe("text");
  });

  it("refuses broken and batched bodies", async () => {
    const broken = await mcp({} as Record<string, unknown>);
    expect(broken.status).toBe(200);
    // `{}` has no method: reported as an invalid request rather than crashing.
    expect((broken.body.error as { code: number }).code).toBe(-32600);

    const batch = await mcpBody("[]");
    expect((batch.body.error as { code: number }).code).toBe(-32600);
    expect((batch.body.error as { message: string }).message).toContain("Batch");
  });

  it("refuses GET /mcp and non-WebSocket /ws/device", async () => {
    const { SELF } = await import("cloudflare:test");
    const get = await SELF.fetch("https://relay.test/mcp", {
      headers: { "cf-access-client-id": "test-client-id", "cf-access-client-secret": "test-client-secret" },
    });
    expect(get.status).toBe(405);

    const ws = await SELF.fetch("https://relay.test/ws/device", {
      headers: { "cf-access-client-id": "test-client-id", "cf-access-client-secret": "test-client-secret" },
    });
    expect(ws.status).toBe(426);
  });
});

async function mcpBody(body: string) {
  const { SELF } = await import("cloudflare:test");
  const response = await SELF.fetch("https://relay.test/mcp", {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "cf-access-client-id": "test-client-id",
      "cf-access-client-secret": "test-client-secret",
    },
    body,
  });
  const text = await response.text();
  return { status: response.status, body: text === "" ? {} : (JSON.parse(text) as Record<string, unknown>) };
}
