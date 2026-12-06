/**
 * `RELAY_MCP_ADMINS`: a principal listed there may address every device over
 * `/mcp`; everyone else stays on its own device. Two devices are registered
 * through the real WebSocket path so the tests see the same rows a deployment
 * would (SQLite-backed, not a stub store).
 */

import { reset } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  BOT_REVIEWER,
  callTool,
  connectDevice,
  deviceIdFor,
  sayHello,
  type DeviceOptions,
} from "./helpers.js";

const BOT_ON_B = "0b3c2a1e-77d4-4f4b-91c2-6a5d8e0f1b23";

const deviceB: DeviceOptions = {
  clientId: "device-b",
  envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b" },
};

/** Device A ("test-client-id") is the admin in these tests. */
const ADMIN = { RELAY_MCP_ADMINS: "access:test-client-id" };
const adminOptions: DeviceOptions = { envOverrides: ADMIN };
const adminBDeviceOptions: DeviceOptions = {
  clientId: "device-b",
  envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b", ...ADMIN },
};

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
  it("shows every device and every bot to a listed principal only", async () => {
    await withDevices(async () => {
      const adminDevices = (await callTool("list_devices", {}, adminOptions))
        .devices as Record<string, unknown>[];
      expect(ids(adminDevices, "device_id")).toEqual(
        [deviceIdFor(), deviceIdFor("device-b")].sort(),
      );

      const adminBots = (await callTool("list_bots", {}, adminOptions))
        .bots as Record<string, unknown>[];
      // A holds Developer and the paused Reviewer; B holds its own bot.
      expect(ids(adminBots, "bot_id")).toEqual([BOT_DEVELOPER, BOT_REVIEWER, BOT_ON_B].sort());

      const narrowed = (await callTool("list_bots", { device_id: deviceIdFor("device-b") }, adminOptions))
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
      const ambiguous = await callTool(
        "send_message",
        { bot_id: BOT_ON_B, body: "no device_id" },
        adminOptions,
      );
      expect(ambiguous.error).toMatchObject({ code: "ambiguous_device", status: 400 });

      const sent = await callTool(
        "send_message",
        { bot_id: BOT_ON_B, body: "to B", device_id: deviceIdFor("device-b") },
        adminOptions,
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
      const sent = await callTool(
        "send_message",
        { bot_id: BOT_ON_B, body: "cross-device", device_id: deviceIdFor("device-b") },
        adminOptions,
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

      const status = await callTool("get_message_status", { message_id: messageId }, adminOptions);
      expect(status.state).toBe("reply_received");
      expect(status.has_reply).toBe(true);

      const thread = (await callTool("list_messages", { conversation: messageId }, adminOptions))
        .messages as Record<string, unknown>[];
      expect(thread.map((row) => row.body)).toContain("answered on B");

      // The reply is an inbox message on B: the admin can read and ack it.
      const replyId = thread.find((row) => row.body === "answered on B")?.message_id as string;
      expect((await callTool("get_message", { message_id: replyId }, adminOptions)).message).toMatchObject(
        { message_id: replyId, read: false },
      );
      expect(await callTool("acknowledge", { message_id: replyId }, adminOptions)).toMatchObject({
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

  it("ignores malformed RELAY_MCP_ADMINS entries", async () => {
    await withDevices(async () => {
      // A bare client id (no `access:` and not an email) is not a principal.
      const bare = await callTool("list_devices", {}, {
        envOverrides: { RELAY_MCP_ADMINS: "test-client-id" },
      });
      expect(ids(bare.devices as Record<string, unknown>[], "device_id")).toEqual([deviceIdFor()]);
      // An entry with inner whitespace is dropped for the same reason.
      const spaced = await callTool("list_devices", {}, {
        envOverrides: { RELAY_MCP_ADMINS: "access:test client id, " },
      });
      expect(ids(spaced.devices as Record<string, unknown>[], "device_id")).toEqual([deviceIdFor()]);
      // The email form also matches: an Access user JWT's client id is the email.
      const email = await callTool("list_devices", {}, {
        envOverrides: { RELAY_MCP_ADMINS: "someone@example.com, Test-Client-Id@example.com" },
      });
      expect(ids(email.devices as Record<string, unknown>[], "device_id")).toEqual([deviceIdFor()]);
    });
  });

});
