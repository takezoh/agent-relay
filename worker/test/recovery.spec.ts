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

      device.send({ type: "nack", message_id: messageId, reason: "daemon restarting" });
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

  it("expires a message whose TTL has passed", async () => {
    const device = await connectDevice();
    try {
      await sayHello(device);
      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "old" });
      const messageId = (sent.message as Record<string, unknown>).message_id as string;
      await device.nextFrame((frame) => frame.type === "dispatch");

      // Age the row past BRIDGE_TTL_SECONDS (86400 in the test bindings).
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
});
