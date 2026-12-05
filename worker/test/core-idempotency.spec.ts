import { describe, expect, it } from "vitest";

import {
  MAX_BODY_BYTES,
  MAX_IDEMPOTENCY_KEY_LENGTH,
  decideIdempotency,
  fingerprint,
  isMessageId,
  isUuid,
  validateSendMessage,
} from "../src/core/idempotency.js";

const BOT = "c915bfa1-c423-4deb-96f3-3552d45f0222";

function expectInvalid(args: Record<string, unknown>, code: string): void {
  const result = validateSendMessage(args);
  expect(result.ok).toBe(false);
  if (!result.ok) {
    expect(result.code).toBe(code);
    expect(result.status).toBeGreaterThanOrEqual(400);
  }
}

describe("send_message validation", () => {
  it("accepts the minimal valid input", () => {
    const result = validateSendMessage({ bot_id: BOT, body: "hello" });
    expect(result).toEqual({ ok: true, value: { bot_id: BOT, body: "hello" } });
  });

  it("keeps optional fields", () => {
    const result = validateSendMessage({
      bot_id: BOT,
      body: "hello",
      subject: "CI",
      reply_to: "msg_0123456789ab",
      idempotency_key: "abc",
      bot_name: "Developer",
    });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.value).toEqual({
        bot_id: BOT,
        body: "hello",
        subject: "CI",
        reply_to: "msg_0123456789ab",
        idempotency_key: "abc",
        bot_name: "Developer",
      });
    }
  });

  it("rejects a non-UUID bot id, empty body, oversize body and bad optionals", () => {
    expectInvalid({ bot_id: "Developer", body: "x" }, "invalid_bot_id");
    expectInvalid({ bot_id: BOT, body: "   " }, "empty_body");
    expectInvalid({ bot_id: BOT, body: "x".repeat(MAX_BODY_BYTES + 1) }, "body_too_large");
    expectInvalid({ bot_id: BOT, body: "x", subject: 7 }, "invalid_subject");
    expectInvalid({ bot_id: BOT, body: "x", reply_to: "nope" }, "invalid_reply_to");
    expectInvalid({ bot_id: BOT, body: "x", idempotency_key: "  " }, "invalid_idempotency_key");
    expectInvalid(
      { bot_id: BOT, body: "x", idempotency_key: "k".repeat(MAX_IDEMPOTENCY_KEY_LENGTH + 1) },
      "invalid_idempotency_key",
    );
    expectInvalid({ bot_id: BOT, body: "x", bot_name: 1 }, "invalid_bot_name");
  });

  it("ignores a caller-declared device_id (identity comes from the credential)", () => {
    const result = validateSendMessage({
      bot_id: BOT,
      body: "x",
      device_id: "stub:someone-else",
    });
    expect(result.ok).toBe(true);
    if (result.ok) expect(Object.keys(result.value)).not.toContain("device_id");
  });

  it("recognises the id shapes the bridge uses", () => {
    expect(isUuid(BOT)).toBe(true);
    expect(isUuid("c915bfa1")).toBe(false);
    expect(isMessageId("msg_0123456789ab")).toBe(true);
    expect(isMessageId("msg_XYZ")).toBe(false);
  });
});

describe("idempotency decision", () => {
  const incoming = { bot_id: BOT, body: "hello", idempotency_key: "k1", device_id: "stub:a" };

  it("creates when there is no key or no stored row", () => {
    expect(decideIdempotency(null, { ...incoming, idempotency_key: undefined }).action).toBe(
      "create",
    );
    expect(decideIdempotency(null, incoming).action).toBe("create");
  });

  it("replays the same key with the same content", () => {
    const existing = { device_id: "stub:a", bot_id: BOT, body: "hello" };
    const decision = decideIdempotency(existing, incoming);
    expect(decision).toEqual({ action: "replay", reason: "same_key_same_content" });
  });

  it("conflicts on the same key with different content", () => {
    const existing = { device_id: "stub:a", bot_id: BOT, body: "hello", subject: "A" };
    expect(decideIdempotency(existing, { ...incoming, subject: "B" }).action).toBe("conflict");
    expect(decideIdempotency(existing, { ...incoming, body: "other" }).action).toBe("conflict");
    expect(decideIdempotency(existing, { ...incoming, reply_to: "msg_0123456789ab" }).action).toBe(
      "conflict",
    );
  });

  it("is scoped per device", () => {
    const existing = { device_id: "stub:b", bot_id: BOT, body: "hello" };
    expect(decideIdempotency(existing, incoming).action).toBe("create");
  });

  it("fingerprints only the delivered content", () => {
    expect(fingerprint({ bot_id: BOT, body: "hello" })).toBe(
      fingerprint({ bot_id: BOT, body: "hello", bot_name: "another name" }),
    );
  });
});
