import { reset, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  BOT_REVIEWER,
  callTool,
  connectDevice,
  deviceIdFor,
  routerStub,
  sayHello,
  type OpenedSocket,
} from "./helpers.js";

// The plugin no longer provides per-test isolated storage, so each test starts
// from an empty database.
beforeEach(async () => {
  await reset();
});

async function messageRows(): Promise<Record<string, unknown>[]> {
  return runInDurableObject(routerStub(), (_instance, state) =>
    state.storage.sql.exec<Record<string, string | number | null>>("SELECT * FROM messages").toArray(),
  );
}

async function withDevice(
  body: (device: OpenedSocket) => Promise<void>,
): Promise<void> {
  const device = await connectDevice();
  try {
    await sayHello(device);
    await body(device);
  } finally {
    device.close();
  }
  // Let the close reach the router before the test's storage stack is reset.
  await device.closed;
}

describe("send_message: persist before accept", () => {
  it("answers accepted only after the row exists", async () => {
    await withDevice(async () => {
      const sent = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "hello",
        subject: "CI",
      });
      expect(sent.accepted).toBe(true);
      expect(sent.status).toBe(202);
      expect(sent.idempotent_replay).toBe(false);
      const message = sent.message as Record<string, unknown>;
      expect(message.state).toBe("queued");
      expect(message.device_id).toBe(deviceIdFor());
      expect(message.message_id).toMatch(/^msg_[0-9a-f]{12}$/);
      expect(message.acks).toMatchObject({ daemon_at: null, orca_at: null });

      // A separate request sees the persisted row.
      const read = await callTool("get_message", { message_id: message.message_id });
      expect((read.message as Record<string, unknown>).body).toBe("hello");
      expect(await messageRows()).toHaveLength(1);
    });
  });

  it("returns an error and stores nothing when the write fails", async () => {
    await withDevice(async () => {
      const stub = routerStub();
      await runInDurableObject(stub, (_instance, state) => {
        state.storage.sql.exec(
          `CREATE TRIGGER reject_insert BEFORE INSERT ON messages
           BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
        );
      });

      const failed = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "lost?" });
      expect(failed.accepted).toBeUndefined();
      expect(failed.error).toMatchObject({ code: "storage_error", status: 503 });
      expect(await messageRows()).toHaveLength(0);

      await runInDurableObject(stub, (_instance, state) => {
        state.storage.sql.exec(`DROP TRIGGER reject_insert`);
      });
      const retried = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "kept" });
      expect(retried.accepted).toBe(true);
      expect(await messageRows()).toHaveLength(1);
    });
  });

  it("refuses a bot that is not in this device's snapshot", async () => {
    await withDevice(async () => {
      const failed = await callTool("send_message", {
        bot_id: "00000000-0000-4000-8000-000000000000",
        body: "hello",
      });
      expect(failed.error).toMatchObject({ code: "unknown_bot", status: 404 });
      expect(await messageRows()).toHaveLength(0);
    });
  });
});

describe("send_message: idempotency", () => {
  it("replays the same message id and never stores a duplicate", async () => {
    await withDevice(async () => {
      const first = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "hello",
        idempotency_key: "key-1",
      });
      const second = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "hello",
        idempotency_key: "key-1",
      });
      const firstMessage = first.message as Record<string, unknown>;
      const secondMessage = second.message as Record<string, unknown>;
      expect(second.idempotent_replay).toBe(true);
      expect(secondMessage.message_id).toBe(firstMessage.message_id);
      expect(await messageRows()).toHaveLength(1);

      const list = await callTool("list_messages", { direction: "sent" });
      expect(list.messages as unknown[]).toHaveLength(1);
    });
  });

  it("treats the same key with different content as a conflict", async () => {
    await withDevice(async () => {
      await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "hello",
        idempotency_key: "key-2",
      });
      const conflict = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "different",
        idempotency_key: "key-2",
      });
      expect(conflict.error).toMatchObject({ code: "idempotency_conflict", status: 409 });
      expect(await messageRows()).toHaveLength(1);
    });
  });
});

describe("message lifecycle through the daemon", () => {
  it("walks queued -> dispatching -> delivered -> reply_received with distinct ACKs", async () => {
    await withDevice(async (device) => {
      const sent = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "please review",
        subject: "PR",
      });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;

      const dispatch = await device.nextFrame((frame) => frame.type === "dispatch");
      expect(dispatch.message).toMatchObject({
        message_id: messageId,
        bot_id: BOT_DEVELOPER,
        bot_name: "Developer",
        body: "please review",
        subject: "PR",
      });
      expect(dispatch.attempt).toBe(1);
      // C-8: the frame carries its revision and the message's deadline.
      expect(dispatch.protocol).toBe(1);
      expect(dispatch.expires_at).toBeTypeOf("string");
      expect(Date.parse(dispatch.expires_at as string)).toBeGreaterThan(Date.now());
      expect((await callTool("get_message_status", { message_id: messageId })).state).toBe(
        "dispatching",
      );

      // Daemon ACK: the device holds the frame, delivery has not happened.
      device.send({ type: "ack", stage: "daemon", message_id: messageId });
      const daemonAck = await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.stage === "daemon",
      );
      expect(daemonAck.state).toBe("dispatching");
      const afterDaemon = await callTool("get_message_status", { message_id: messageId });
      expect(afterDaemon).toMatchObject({ state: "dispatching", orca_message_id: null });
      expect((afterDaemon.acks as Record<string, unknown>).daemon_at).toBeTypeOf("string");

      // Orca ACK: the CLI accepted the send (the bot now holds it).
      device.send({
        type: "ack",
        stage: "orca",
        message_id: messageId,
        orca_message_id: "msg_0219ae473770",
      });
      const orcaAck = await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.stage === "orca",
      );
      expect(orcaAck.state).toBe("delivered");
      const afterOrca = await callTool("get_message_status", { message_id: messageId });
      expect(afterOrca).toMatchObject({
        state: "delivered",
        orca_message_id: "msg_0219ae473770",
        terminal: false,
        has_reply: false,
      });
      expect((afterOrca.acks as Record<string, unknown>).orca_at).toBeTypeOf("string");

      // The bot's answer arrives as a separate message, matched by requestId.
      device.send({
        type: "reply",
        request_id: messageId,
        orca_message_id: "msg_5d74b9d681cb",
        kind: "reply",
        body: "LGTM",
        from_handle: "orca_session_id:aaa",
      });
      await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.state === "reply_received",
      );
      const final = await callTool("get_message", { message_id: messageId });
      expect(final.message).toMatchObject({ state: "reply_received", direction: "sent" });
      // The answer is its own message: the inbox holds it, the request does not.
      expect(final.message).not.toHaveProperty("reply");
      const inbox = (await callTool("list_messages")).messages as Record<string, unknown>[];
      expect(inbox).toHaveLength(1);
      expect(inbox[0]).toMatchObject({
        direction: "received",
        reply_to: messageId,
        kind: "reply",
        body: "LGTM",
        read: false,
      });
      expect((await callTool("get_message_status", { message_id: messageId })).terminal).toBe(true);
    });
  });

  it("refuses an out-of-order ACK and a reply for a message it does not have", async () => {
    await withDevice(async (device) => {
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "hello" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");

      device.send({ type: "ack", stage: "orca", message_id: messageId, orca_message_id: "msg_1" });
      await device.nextNewFrame((frame) => frame.type === "ack_recorded" && frame.stage === "orca");

      // delivered -> dispatching is not a legal transition.
      device.send({ type: "ack", stage: "daemon", message_id: messageId });
      const rejected = await device.nextNewFrame((frame) => frame.type === "error");
      expect(rejected.code).toBe("illegal_transition");
      expect((await callTool("get_message_status", { message_id: messageId })).state).toBe(
        "delivered",
      );

      // A reply is only an answer to a request this device was given.
      device.send({
        type: "reply",
        request_id: "msg_ffffffffffff",
        orca_message_id: "msg_x",
        body: "to nobody",
      });
      const unknown = await device.nextNewFrame((frame) => frame.type === "error");
      expect(unknown.code).toBe("unknown_message");
      expect((await callTool("list_messages")).messages as unknown[]).toHaveLength(0);

      // A reply that beats its Orca ack is not an illegal transition: the ACK
      // loss path leaves the request in dispatching, and the answer is still
      // evidence that the message arrived (protocol/README, reply_received).
      const second = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "second" });
      const secondId = (second.message as Record<string, unknown>).message_id as string;
      device.send({
        type: "reply",
        request_id: secondId,
        orca_message_id: "msg_x",
        body: "answer before the ack",
      });
      await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.state === "reply_received",
      );
      expect((await callTool("get_message_status", { message_id: secondId })).state).toBe(
        "reply_received",
      );
    });
  });

  it("keeps messages queued while offline and dispatches them on reconnect", async () => {
    await withDevice(async (device) => {
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "while away" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");
      device.close();
      await device.closed;

      const second = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "offline" });
      const secondId = (second.message as Record<string, unknown>).message_id as string;
      const status = await callTool("get_message_status", { message_id: secondId });
      expect(status.state).toBe("queued");
      const devices = await callTool("list_devices");
      expect((devices.devices as Record<string, unknown>[])[0]?.connected).toBe(false);

      const reconnected = await connectDevice();
      try {
        reconnected.send({
          type: "hello",
          protocol: 1,
          observed_at: new Date().toISOString(),
          bots: [],
        });
        const dispatch = await reconnected.nextFrame(
          (frame) => frame.type === "dispatch" && (frame.message as Record<string, unknown>).message_id === secondId,
        );
        expect(dispatch.attempt).toBe(1);
        expect((await callTool("get_message_status", { message_id: messageId })).state).toBe(
          "dispatching",
        );
      } finally {
        reconnected.close();
        await reconnected.closed;
      }
    });
  });
});

describe("tool return shapes", () => {
  it("returns the documented fields for all seven tools", async () => {
    await withDevice(async (device) => {
      const devices = await callTool("list_devices");
      expect(devices.status).toBe(200);
      const deviceRow = (devices.devices as Record<string, unknown>[])[0];
      expect(Object.keys(deviceRow!).sort()).toEqual([
        "connected",
        "connected_at",
        "device_id",
        "last_refresh_error",
        "last_seen",
        "name",
        "observed_at",
        "platform",
        "stale",
        "stale_reasons",
      ]);
      expect(deviceRow).toMatchObject({
        device_id: deviceIdFor(),
        name: "test-laptop",
        platform: "linux",
        connected: true,
      });

      const bots = await callTool("list_bots", { device_id: deviceIdFor() });
      expect(bots.status).toBe(200);
      expect(bots.device_id).toBe(deviceIdFor());
      const bot = (bots.bots as Record<string, unknown>[])[0];
      expect(Object.keys(bot!).sort()).toEqual([
        "bot_id",
        "device_id",
        "name",
        "observed_at",
        "paused",
        "specialty",
        "stale",
      ]);
      expect(bot!.paused).toBe(false);

      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "shape" });
      expect(Object.keys(sent).sort()).toEqual([
        "accepted",
        "idempotent_replay",
        "message",
        "status",
      ]);
      const message = sent.message as Record<string, unknown>;
      expect(Object.keys(message).sort()).toEqual([
        "acks",
        "attempts",
        "body",
        "bot_id",
        "bot_name",
        "created_at",
        "device_id",
        "direction",
        "last_error",
        "message_id",
        "orca_message_id",
        "reply_to",
        "state",
        "subject",
        "updated_at",
      ]);
      await device.nextFrame((frame) => frame.type === "dispatch");

      // The inbox is empty until the bot answers; the request is still listable.
      const empty = await callTool("list_messages");
      expect(empty.status).toBe(200);
      expect(empty.messages as unknown[]).toHaveLength(0);
      expect(empty.next_cursor).toBeNull();
      const sentList = await callTool("list_messages", {
        direction: "sent",
        bot_id: BOT_DEVELOPER,
        limit: 5,
      });
      expect(sentList.status).toBe(200);
      expect(sentList.messages as unknown[]).toHaveLength(1);
      expect(Object.keys((sentList.messages as Record<string, unknown>[])[0]!).sort()).toEqual([
        "body",
        "created_at",
        "direction",
        "kind",
        "message_id",
        "read",
        "reply_to",
      ]);

      device.send({
        type: "reply",
        request_id: message.message_id,
        orca_message_id: "msg_5d74b9d681cb",
        kind: "reply",
        body: "shape answer",
        from_handle: "orca_session_id:aaa",
      });
      await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.state === "reply_received",
      );
      const inbox = await callTool("list_messages");
      const item = (inbox.messages as Record<string, unknown>[])[0]!;
      expect(Object.keys(item).sort()).toEqual([
        "body",
        "created_at",
        "direction",
        "kind",
        "message_id",
        "read",
        "reply_to",
      ]);
      const got = await callTool("get_message", { message_id: item.message_id });
      const inboxMessage = got.message as Record<string, unknown>;
      expect(inboxMessage).toMatchObject({ read: false, reply_to: message.message_id, kind: "reply" });
      expect(Object.keys(inboxMessage).sort()).toEqual([
        "body",
        "created_at",
        "device_id",
        "direction",
        "from_handle",
        "kind",
        "message_id",
        "orca_message_id",
        "read",
        "reply_to",
        "updated_at",
      ]);

      const acked = await callTool("acknowledge", { message_id: item.message_id });
      expect(acked).toMatchObject({ message_id: item.message_id, read: true });

      const status = await callTool("get_message_status", {
        message_id: message.message_id,
      });
      expect(Object.keys(status).sort()).toEqual([
        "acks",
        "attempts",
        "expires_at",
        "has_reply",
        "last_error",
        "message_id",
        "orca_message_id",
        "state",
        "status",
        "terminal",
        "updated_at",
      ]);
      // Status never carries the body.
      expect(status).not.toHaveProperty("body");
      expect(status.expires_at).toBeTypeOf("string");
    });
  });

  it("reports a paused bot and still dispatches to it (C-14)", async () => {
    await withDevice(async (device) => {
      const bots = await callTool("list_bots", { device_id: deviceIdFor() });
      const rows = bots.bots as Record<string, unknown>[];
      expect(rows.find((bot) => bot.bot_id === BOT_DEVELOPER)?.paused).toBe(false);
      expect(rows.find((bot) => bot.bot_id === BOT_REVIEWER)?.paused).toBe(true);

      // paused is not "undeliverable": Orca starts the bot for a delivery.
      const sent = await callTool("send_message", { bot_id: BOT_REVIEWER, body: "still there?" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      const dispatch = await device.nextFrame((frame) => frame.type === "dispatch");
      expect(dispatch.message).toMatchObject({ message_id: messageId, bot_id: BOT_REVIEWER });
    });
  });

  it("returns the documented error shape for a bad message id and a foreign id", async () => {
    await withDevice(async () => {
      const bad = await callTool("get_message", { message_id: "nope" });
      expect(bad.error).toMatchObject({ code: "invalid_message_id", status: 400 });
      const missing = await callTool("get_message", { message_id: "msg_ffffffffffff" });
      expect(missing.error).toMatchObject({ code: "message_not_found", status: 404 });
    });
  });
});
