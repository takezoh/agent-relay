import { reset } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  BOT_REVIEWER,
  TEST_CLIENT_ID,
  callTool,
  connectDevice,
  deviceIdFor,
  routerStub,
  sayHello,
  type DeviceOptions,
} from "./helpers.js";

const BOT_ON_B = "0b3c2a1e-77d4-4f4b-91c2-6a5d8e0f1b23";

const deviceB: DeviceOptions = {
  clientId: "device-b",
  envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b" },
};

// Exercise the router's admin context separately from JWT verification.
async function callAsAdmin(name: string, args: Record<string, unknown> = {}) {
  const response = await routerStub().fetch(new Request("https://relay.test/mcp", {
    method: "POST",
    headers: {
      "x-relay-device": deviceIdFor(),
      "x-relay-client": TEST_CLIENT_ID,
      "x-relay-via": "stub",
      "x-relay-admin": "1",
    },
    body: JSON.stringify({
      jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args },
    }),
  }));
  expect(response.status).toBe(200);
  const body = await response.json<{ result: { structuredContent: Record<string, unknown> } }>();
  return body.result.structuredContent;
}

beforeEach(async () => {
  await reset();
});

async function withDevices(
  body: (devices: { a: Awaited<ReturnType<typeof connectDevice>>; b: Awaited<ReturnType<typeof connectDevice>> }) => Promise<void>,
): Promise<void> {
  const a = await connectDevice();
  const b = await connectDevice(deviceB);
  try {
    await sayHello(a);
    await sayHello(b, [{ bot_id: BOT_ON_B, name: "Reviewer" }]);
    await body({ a, b });
  } finally {
    a.close();
    b.close();
    await Promise.all([a.closed, b.closed]);
  }
}

function ids(rows: Record<string, unknown>[], key: string): string[] {
  return rows.map((row) => row[key] as string).sort();
}

describe("admin over /mcp", () => {
  it("shows every device and every bot in the admin context", async () => {
    await withDevices(async () => {
      const adminDevices = (await callAsAdmin("list_devices"))
        .devices as Record<string, unknown>[];
      expect(ids(adminDevices, "device_id")).toEqual(
        [deviceIdFor(), deviceIdFor("device-b")].sort(),
      );

      const adminBots = (await callAsAdmin("list_bots"))
        .bots as Record<string, unknown>[];
      // A holds Developer and the paused Reviewer; B holds its own bot.
      expect(ids(adminBots, "bot_id")).toEqual([BOT_DEVELOPER, BOT_REVIEWER, BOT_ON_B].sort());

      const narrowed = (await callAsAdmin("list_bots", { device_id: deviceIdFor("device-b") }))
        .bots as Record<string, unknown>[];
      expect(ids(narrowed, "bot_id")).toEqual([BOT_ON_B]);
      expect(narrowed[0]?.device_id).toBe(deviceIdFor("device-b"));

      // The same calls from a principal that is not listed see one device.
      const plainDevices = (await callTool("list_devices", {}, deviceB))
        .devices as Record<string, unknown>[];
      expect(ids(plainDevices, "device_id")).toEqual([deviceIdFor("device-b")]);
      expect(
        (await callTool("list_bots", { device_id: deviceIdFor() }, deviceB)).error,
      ).toMatchObject({ code: "device_not_visible", status: 403 });
    });
  });

  it("treats an empty RELAY_MCP_ADMINS as no admin at all", async () => {
    await withDevices(async () => {
      const empty: DeviceOptions = { envOverrides: { RELAY_MCP_ADMINS: "" } };
      const devices = (await callTool("list_devices", {}, empty))
        .devices as Record<string, unknown>[];
      expect(ids(devices, "device_id")).toEqual([deviceIdFor()]);
      expect(
        (await callTool("list_bots", { device_id: deviceIdFor("device-b") }, empty)).error,
      ).toMatchObject({ code: "device_not_visible", status: 403 });
    });
  });

  it("sends to another device, but refuses to guess between two of them", async () => {
    await withDevices(async ({ b }) => {
      const ambiguous = await callAsAdmin(
        "send_message",
        { bot_id: BOT_ON_B, body: "no device_id" },
      );
      expect(ambiguous.error).toMatchObject({ code: "ambiguous_device", status: 400 });

      const sent = await callAsAdmin(
        "send_message",
        { bot_id: BOT_ON_B, body: "to B", device_id: deviceIdFor("device-b") },
      );
      expect(sent.accepted).toBe(true);
      const message = sent.message as Record<string, unknown>;
      expect(message.device_id).toBe(deviceIdFor("device-b"));
      const messageId = message.message_id as string;

      const dispatch = await b.nextNewFrame((frame) => frame.type === "dispatch");
      expect((dispatch.message as Record<string, unknown>).message_id).toBe(messageId);

      // A non-admin naming another device still sends as itself (design F10).
      const own = await callTool(
        "send_message",
        { bot_id: BOT_ON_B, body: "from B", device_id: deviceIdFor() },
        deviceB,
      );
      expect((own.message as Record<string, unknown>).device_id).toBe(deviceIdFor("device-b"));
    });
  });

  it("follows a request and its reply across devices", async () => {
    await withDevices(async ({ b }) => {
      const sent = await callAsAdmin(
        "send_message",
        { bot_id: BOT_ON_B, body: "cross-device", device_id: deviceIdFor("device-b") },
      );
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await b.nextNewFrame((frame) => frame.type === "dispatch");

      b.send({
        type: "reply",
        request_id: messageId,
        orca_message_id: "orca_cross",
        kind: "reply",
        body: "answered on B",
        from_handle: "orca_session_id:bbb",
      });
      await b.nextNewFrame((frame) => frame.type === "ack_recorded" && frame.message_id === messageId);

      const status = await callAsAdmin("get_message_status", { message_id: messageId });
      expect(status.state).toBe("reply_received");
      expect(status.has_reply).toBe(true);

      const thread = (await callAsAdmin("list_messages", { conversation: messageId }))
        .messages as Record<string, unknown>[];
      expect(thread.map((row) => row.body)).toContain("answered on B");

      // The reply is an inbox message on B: the admin can read and ack it.
      const replyId = thread.find((row) => row.body === "answered on B")?.message_id as string;
      expect((await callAsAdmin("get_message", { message_id: replyId })).message).toMatchObject(
        { message_id: replyId, read: false },
      );
      expect(await callAsAdmin("acknowledge", { message_id: replyId })).toMatchObject({
        message_id: replyId,
        read: true,
      });

      // An unlisted principal that owns none of these rows cannot look them up.
      expect(
        (
          await callTool("get_message_status", { message_id: messageId }, {
            clientId: "device-c",
            envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-c" },
          })
        ).error,
      ).toMatchObject({ code: "message_not_found", status: 404 });
    });
  });

  it("does not grant admin access to stub credentials", async () => {
    await withDevices(async () => {
      const devices = await callTool("list_devices", {}, {
        envOverrides: { RELAY_MCP_ADMINS: "access:test-client-id,test-client-id" },
      });
      expect(devices.devices).toMatchObject([{ device_id: deviceIdFor() }]);
      expect(devices.devices).toHaveLength(1);
    });
  });
});
