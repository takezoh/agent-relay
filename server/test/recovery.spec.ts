import { reset, runDurableObjectAlarm, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";

import {
  BOT_DEVELOPER,
  callTool,
  connectDevice,
  routerStub,
  sayHello,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});

describe("router alarm", () => {
  it("retries a NACKed message on the next alarm", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "retry me" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      const first = await device.nextFrame((frame) => frame.type === "dispatch");
      expect(first.attempt).toBe(1);

      device.send({
        type: "nack",
        message_id: messageId,
        reason: "daemon restarting",
        code: "bot_list_failed",
      });
      const acked = await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.message_id === messageId,
      );
      expect(acked.state).toBe("queued");
      const queued = await callTool("get_message_status", { message_id: messageId });
      expect(queued).toMatchObject({ state: "queued", last_error: "daemon restarting" });

      expect(await runDurableObjectAlarm(routerStub())).toBe(true);
      const second = await device.nextNewFrame(
        (frame) =>
          frame.type === "dispatch" &&
          (frame.message as Record<string, unknown>).message_id === messageId,
      );
      expect(second.attempt).toBe(2);
      expect((await callTool("get_message_status", { message_id: messageId })).state).toBe(
        "dispatching",
      );
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("marks an unknown_outcome nack as unknown and does not resend it", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "maybe sent" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");

      // The daemon could not tell whether the CLI sent it (C-6/C-7).
      device.send({
        type: "nack",
        message_id: messageId,
        reason: "orca orchestration send timed out; the outcome is unknown",
        code: "unknown_outcome",
      });
      const acked = await device.nextNewFrame(
        (frame) => frame.type === "ack_recorded" && frame.message_id === messageId,
      );
      expect(acked.state).toBe("unknown");
      const status = await callTool("get_message_status", { message_id: messageId });
      expect(status).toMatchObject({
        state: "unknown",
        terminal: true,
        last_error: "orca orchestration send timed out; the outcome is unknown",
      });

      // Nothing may be re-dispatched, not even on the next alarm.
      expect(await runDurableObjectAlarm(routerStub())).toBe(true);
      expect(
        device.frames.filter(
          (frame) =>
            frame.type === "dispatch" &&
            (frame.message as Record<string, unknown>).message_id === messageId,
        ),
      ).toHaveLength(1);
      expect((await callTool("get_message_status", { message_id: messageId })).state).toBe(
        "unknown",
      );
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("refuses a nack without a code instead of guessing that it is retryable", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "no code" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");

      device.send({ type: "nack", message_id: messageId, reason: "no code" });
      const error = await device.nextNewFrame((frame) => frame.type === "error");
      expect(error.code).toBe("bad_frame");
      expect((await callTool("get_message_status", { message_id: messageId })).state).toBe(
        "dispatching",
      );
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("expires a message whose TTL has passed", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "old" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");

      // Age the row past RELAY_TTL_SECONDS (86400 in the test bindings).
      await runInDurableObject(routerStub(), (_instance, state) => {
        state.storage.sql.exec(
          `UPDATE messages SET created_at = ? WHERE id = ?`,
          "2020-01-01T00:00:00.000Z",
          messageId,
        );
      });

      expect(await runDurableObjectAlarm(routerStub())).toBe(true);
      const status = await callTool("get_message_status", { message_id: messageId });
      expect(status).toMatchObject({ state: "expired", terminal: true, last_error: "ttl" });
      expect(status.expires_at).toBe("2020-01-02T00:00:00.000Z");
    } finally {
      device.close();
      await device.closed;
    }
  });

  it("expires a queued row instead of sending a frame past its deadline", async () => {
    const offline = await connectDevice();
    await sayHello(offline);
    offline.close();
    await offline.closed;

    // Queued while the device is away, then aged past RELAY_TTL_SECONDS.
    const stale = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "too late" });
    const staleId = (stale.message as Record<string, unknown>).message_id as string;
    await runInDurableObject(routerStub(), (_instance, state) => {
      state.storage.sql.exec(
        `UPDATE messages SET created_at = ? WHERE id = ?`,
        "2020-01-01T00:00:00.000Z",
        staleId,
      );
    });

    const device = await connectDevice();
    try {
      await sayHello(device);
      // A fresh message triggers delivery; the stale row must be expired, not
      // sent with a deadline the daemon would refuse (C-8).
      const fresh = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "on time" });
      const freshId = (fresh.message as Record<string, unknown>).message_id as string;
      const dispatch = await device.nextNewFrame(
        (frame) =>
          frame.type === "dispatch" &&
          (frame.message as Record<string, unknown>).message_id === freshId,
      );
      expect(Date.parse(dispatch.expires_at as string)).toBeGreaterThan(Date.now());

      const staleStatus = await callTool("get_message_status", { message_id: staleId });
      expect(staleStatus).toMatchObject({ state: "expired", last_error: "ttl" });
      const dispatched = device.frames.filter(
        (frame) =>
          frame.type === "dispatch" &&
          (frame.message as Record<string, unknown>).message_id === staleId,
      );
      expect(dispatched).toEqual([]);
    } finally {
      device.close();
      await device.closed;
    }
  });
});
