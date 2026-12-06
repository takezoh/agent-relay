import { evictDurableObject, reset, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  callTool,
  connectDevice,
  deviceIdFor,
  routerStub,
  sayHello,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

describe("WebSocket hibernation", () => {
  it("keeps the socket and the state across an eviction", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "before eviction" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame(
        (frame) =>
          frame.type === "dispatch" &&
          (frame.message as Record<string, unknown>).message_id === messageId,
      );

      const stub = routerStub();
      await evictDurableObject(stub, { webSockets: "hibernate" });

      // The hibernated socket survived the eviction...
      const socketCount = await runInDurableObject(stub, (_instance, state) =>
        state.getWebSockets().length,
      );
      expect(socketCount).toBe(1);

      // ...and resumes in a fresh instance: the attachment still binds it to
      // the device, so the router can answer.
      device.send({ type: "ping" });
      const pong = await device.nextNewFrame((frame) => frame.type === "pong");
      expect(pong.type).toBe("pong");

      // State written before the eviction is still there.
      const status = await callTool("get_message_status", { message_id: messageId });
      expect(status.state).toBe("dispatching");
      const stored = await callTool("get_message", { message_id: messageId });
      expect((stored.message as Record<string, unknown>).body).toBe("before eviction");

      // A new message is dispatched through the resumed socket.
      const second = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "after eviction" });
      const secondId = (second.message as Record<string, unknown>).message_id as string;
      const dispatch = await device.nextNewFrame(
        (frame) =>
          frame.type === "dispatch" &&
          (frame.message as Record<string, unknown>).message_id === secondId,
      );
      expect(dispatch.attempt).toBe(1);

      // An ACK after the eviction still updates the same row.
      device.send({
        type: "ack",
        stage: "orca",
        message_id: secondId,
        orca_message_id: "msg_after_eviction",
      });
      await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.state === "delivered",
      );
      expect((await callTool("get_message_status", { message_id: secondId })).orca_message_id).toBe(
        "msg_after_eviction",
      );
      expect(
        (await callTool("list_messages", { direction: "sent" })).messages as unknown[],
      ).toHaveLength(2);
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("keeps the idempotency index across an eviction", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const first = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "once",
        idempotency_key: "evict-key",
      });
      const firstId = (first.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");

      await evictDurableObject(routerStub(), { webSockets: "hibernate" });

      const replay = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "once",
        idempotency_key: "evict-key",
      });
      expect(replay.idempotent_replay).toBe(true);
      expect((replay.message as Record<string, unknown>).message_id).toBe(firstId);
      expect(
        (await callTool("list_messages", { direction: "sent" })).messages as unknown[],
      ).toHaveLength(1);

      const conflict = await callTool("send_message", {
        bot_id: BOT_DEVELOPER,
        body: "different",
        idempotency_key: "evict-key",
      });
      expect(conflict.error).toMatchObject({ code: "idempotency_conflict", status: 409 });
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("keeps queued messages across an eviction while the device is away", async () => {
    const device = await connectDevice();
    await sayHello(device);
    device.close();
    await device.closed;

    const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "while evicted" });
    const messageId = (sent.message as Record<string, unknown>).message_id as string;
    expect((await callTool("get_message_status", { message_id: messageId })).state).toBe("queued");

    const stub = routerStub();
    await evictDurableObject(stub);
    expect(
      (await callTool("get_message_status", { message_id: messageId })).state,
    ).toBe("queued");

    const reconnected = await connectDevice();
    try {
      await sayHello(reconnected);
      const dispatch = await reconnected.nextFrame(
        (frame) =>
          frame.type === "dispatch" &&
          (frame.message as Record<string, unknown>).message_id === messageId,
      );
      expect(dispatch.attempt).toBe(1);
      const listed = await callTool("list_devices");
      const [row] = (listed.devices as Record<string, unknown>[]);
      expect(row).toMatchObject({ device_id: deviceIdFor(), connected: true });
    } finally {
      reconnected.close();
      await reconnected.closed;
    }
  });

  it("keeps messages queued when the socket is closed by eviction", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      await evictDurableObject(routerStub(), { webSockets: "close" });
      await device.closed;

      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "offline again" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      expect((await callTool("get_message_status", { message_id: messageId })).state).toBe("queued");
    } finally {
      device.close();
    }
  });
});
