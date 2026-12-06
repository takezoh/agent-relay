/**
 * The Remote Inbox (Step 8 batch 2b): a bot's answer is its own message, one
 * request may get several, `list_messages` reads it by default, and
 * `acknowledge` is how Remote records that it processed one.
 *
 * These tests drive the real Worker/DO over the real socket, so the reply
 * frame, the SQL row and the tool result are checked together.
 */

import { reset } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  callTool,
  connectDevice,
  sayHello,
  TEST_CLIENT_SECRET,
  type DeviceOptions,
  type OpenedSocket,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

const DEVICE_B: DeviceOptions = {
  clientId: "device-b",
  secret: TEST_CLIENT_SECRET,
  envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: "device-b" },
};

async function withDevice(body: (device: OpenedSocket) => Promise<void>): Promise<void> {
  const device = await connectDevice();
  try {
    await sayHello(device);
    await body(device);
  } finally {
    device.close();
    await device.closed;
  }
}

async function sendRequest(device: OpenedSocket, text: string): Promise<string> {
  const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: text });
  const messageId = (sent.message as Record<string, unknown>).message_id as string;
  await device.nextNewFrame(
    (frame) => frame.type === "dispatch" && (frame.message as Record<string, unknown>).message_id === messageId,
  );
  return messageId;
}

async function sendReply(
  device: OpenedSocket,
  requestId: string,
  text: string,
  kind: "reply" | "progress" | "error" = "reply",
): Promise<void> {
  device.send({
    type: "reply",
    request_id: requestId,
    orca_message_id: `orca_${text.replace(/\W+/g, "_").slice(0, 12)}`,
    kind,
    body: text,
    from_handle: "orca_session_id:aaa",
  });
  await device.nextNewFrame(
    (frame) => frame.type === "ack_recorded" && frame.message_id === requestId,
  );
}

async function inbox(args: Record<string, unknown> = {}): Promise<Record<string, unknown>[]> {
  return (await callTool("list_messages", args)).messages as Record<string, unknown>[];
}

describe("a reply is its own message", () => {
  it("keeps every answer to one request, with its own id, kind and read flag", async () => {
    await withDevice(async (device) => {
      const requestId = await sendRequest(device, "run the migration");
      await sendReply(device, requestId, "starting", "progress");
      await sendReply(device, requestId, "done, 3 rows", "reply");
      await sendReply(device, requestId, "warning: slow index", "error");

      const rows = await inbox();
      expect(rows).toHaveLength(3);
      expect(rows.map((row) => row.body)).toEqual([
        "starting",
        "done, 3 rows",
        "warning: slow index",
      ]);
      expect(rows.map((row) => row.kind)).toEqual(["progress", "reply", "error"]);
      expect(rows.map((row) => row.reply_to)).toEqual([requestId, requestId, requestId]);
      expect(rows.map((row) => row.direction)).toEqual(["received", "received", "received"]);
      expect(rows.map((row) => row.read)).toEqual([false, false, false]);
      // Three answers must not be three copies of one id.
      expect(new Set(rows.map((row) => row.message_id)).size).toBe(3);
      for (const row of rows) expect(row.message_id).toMatch(/^msg_[0-9a-f]{12}$/);

      // The request keeps its statement of delivery; the answers do not
      // overwrite each other or fail as an illegal transition.
      const status = await callTool("get_message_status", { message_id: requestId });
      expect(status).toMatchObject({ state: "reply_received", has_reply: true, terminal: true });
      const request = (await callTool("get_message", { message_id: requestId }))
        .message as Record<string, unknown>;
      expect(request).toMatchObject({ direction: "sent", state: "reply_received" });
      expect(request).not.toHaveProperty("reply");
    });
  });

  it("resolves a request that expired before the answer arrived", async () => {
    await withDevice(async (device) => {
      const requestId = await sendRequest(device, "late answer please");
      // Nothing is delivered here: make the request terminal first, then answer.
      const { runInDurableObject } = await import("cloudflare:test");
      const { routerStub } = await import("./helpers.js");
      await runInDurableObject(routerStub(), (_instance, state) => {
        state.storage.sql.exec(
          `UPDATE messages SET state = 'expired' WHERE id = ? AND direction = 'sent'`,
          requestId,
        );
      });
      expect((await callTool("get_message_status", { message_id: requestId })).state).toBe(
        "expired",
      );
      await sendReply(device, requestId, "better late than never");
      expect((await callTool("get_message_status", { message_id: requestId })).state).toBe(
        "reply_received",
      );
      expect(await inbox()).toHaveLength(1);
    });
  });

  it("lists the requests this device made with direction: sent, and only the inbox by default", async () => {
    await withDevice(async (device) => {
      const first = await sendRequest(device, "one");
      const second = await sendRequest(device, "two");
      await sendReply(device, first, "answer to one");

      expect((await inbox()).map((row) => row.body)).toEqual(["answer to one"]);
      const sent = await inbox({ direction: "sent" });
      expect(sent.map((row) => row.message_id)).toEqual([first, second]);
      expect(sent.every((row) => row.direction === "sent")).toBe(true);
      // A request has no kind and is never unread.
      expect(sent[0]).toMatchObject({ kind: null, read: null });
      // bot_id narrows the requests, as before.
      expect(await inbox({ direction: "sent", bot_id: "nope" })).toHaveLength(0);
      expect((await callTool("list_messages", { bot_id: BOT_DEVELOPER })).error).toMatchObject({
        code: "invalid_bot_id",
        status: 400,
      });
      expect((await callTool("list_messages", { direction: "both" })).error).toMatchObject({
        code: "invalid_direction",
        status: 400,
      });
    });
  });
});

describe("list_messages cursors", () => {
  it("pages by (created_at, id) without skipping or repeating", async () => {
    await withDevice(async (device) => {
      const requestId = await sendRequest(device, "many answers");
      for (const text of ["a", "b", "c", "d"]) {
        await sendReply(device, requestId, text);
      }

      const seen: string[] = [];
      let cursor: string | null = null;
      let pages = 0;
      do {
        const page = await callTool("list_messages", {
          limit: 3,
          ...(cursor ? { cursor } : {}),
        });
        const rows = page.messages as Record<string, unknown>[];
        expect(rows.length).toBeLessThanOrEqual(3);
        seen.push(...rows.map((row) => row.message_id as string));
        cursor = page.next_cursor as string | null;
        pages += 1;
      } while (cursor !== null && pages < 10);

      expect(seen).toHaveLength(4);
      expect(new Set(seen).size).toBe(4);
      expect(pages).toBe(2); // 3 + 1: the last page says there is no more.
      expect(await inbox()).toHaveLength(4);
    });
  });

  it("refuses a cursor it did not issue", async () => {
    await withDevice(async () => {
      for (const cursor of ["garbage", "aGVsbG8=", 42]) {
        const failed = await callTool("list_messages", { cursor });
        expect(failed.error).toMatchObject({ code: "invalid_cursor", status: 400 });
      }
      const unknownThread = await callTool("list_messages", { conversation: "msg_ffffffffffff" });
      expect(unknownThread.error).toMatchObject({ code: "message_not_found", status: 404 });
    });
  });
});

describe("acknowledge", () => {
  it("flips read and is idempotent", async () => {
    await withDevice(async (device) => {
      const requestId = await sendRequest(device, "please look");
      await sendReply(device, requestId, "looked");

      const [item] = await inbox();
      expect(item!.read).toBe(false);
      const first = await callTool("acknowledge", { message_id: item!.message_id });
      expect(first).toMatchObject({ message_id: item!.message_id, read: true });
      expect(first.status).toBe(200);

      // The same call twice is success, not an error and not a second change.
      const second = await callTool("acknowledge", { message_id: item!.message_id });
      expect(second).toMatchObject({ message_id: item!.message_id, read: true });
      expect(second.status).toBe(200);

      expect((await inbox())[0]!.read).toBe(true);
      expect(await inbox({ unread_only: true })).toHaveLength(0);

      // unread_only is about the inbox: a request is never unread.
      expect((await callTool("list_messages", { unread_only: true, direction: "sent" })).error).toMatchObject(
        { code: "invalid_unread_only", status: 400 },
      );
    });
  });

  it("answers an unreadable id exactly like an unknown one (no oracle)", async () => {
    const deviceA = await connectDevice();
    const deviceB = await connectDevice(DEVICE_B);
    try {
      await sayHello(deviceA);
      await sayHello(deviceB);
      const requestId = await sendRequest(deviceA, "for A only");
      await sendReply(deviceA, requestId, "A's answer");
      const [item] = await inbox();

      // Device B acknowledges A's message: same answer as an id that exists
      // nowhere, so the call cannot be used to probe another device's inbox.
      const foreign = await callTool("acknowledge", { message_id: item!.message_id }, DEVICE_B);
      expect(foreign.error).toMatchObject({ code: "message_not_found", status: 404 });
      const missing = await callTool("acknowledge", { message_id: "msg_ffffffffffff" }, DEVICE_B);
      expect(missing.error).toMatchObject({ code: "message_not_found", status: 404 });
      // A's message is still unread: B's call changed nothing.
      expect((await inbox())[0]!.read).toBe(false);

      // A request is not an inbox message.
      const request = await callTool("acknowledge", { message_id: requestId });
      expect(request.error).toMatchObject({ code: "message_not_acknowledgeable", status: 409 });
      const malformed = await callTool("acknowledge", { message_id: "nope" });
      expect(malformed.error).toMatchObject({ code: "invalid_message_id", status: 400 });
    } finally {
      deviceA.close();
      deviceB.close();
      await Promise.all([deviceA.closed, deviceB.closed]);
    }
  });
});

describe("conversation", () => {
  it("selects one thread from the request id or from any of its answers", async () => {
    await withDevice(async (device) => {
      const requestId = await sendRequest(device, "thread root");
      const other = await sendRequest(device, "another thread");
      await sendReply(device, requestId, "first answer");
      await sendReply(device, requestId, "second answer");
      await sendReply(device, other, "unrelated answer");

      const fromRequest = await inbox({ conversation: requestId });
      expect(fromRequest.map((row) => row.body)).toEqual(["first answer", "second answer"]);

      const replyId = fromRequest[0]!.message_id as string;
      const fromReply = await inbox({ conversation: replyId });
      expect(fromReply.map((row) => row.message_id)).toEqual(
        fromRequest.map((row) => row.message_id),
      );

      // With direction: sent the same thread filter returns the request itself.
      const requestView = await inbox({ conversation: replyId, direction: "sent" });
      expect(requestView.map((row) => row.message_id)).toEqual([requestId]);
    });
  });
});

describe("get_message_status", () => {
  it("stays about requests and says so for an inbox message", async () => {
    await withDevice(async (device) => {
      const requestId = await sendRequest(device, "status please");
      expect(await callTool("get_message_status", { message_id: requestId })).toMatchObject({
        has_reply: false,
      });
      await sendReply(device, requestId, "answered");
      const [item] = await inbox();
      const refused = await callTool("get_message_status", { message_id: item!.message_id });
      expect(refused.error).toMatchObject({ code: "message_not_a_request", status: 409 });
      expect(await callTool("get_message_status", { message_id: requestId })).toMatchObject({
        state: "reply_received",
        has_reply: true,
      });
    });
  });
});
