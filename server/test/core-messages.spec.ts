import { describe, expect, it } from "vitest";

import {
  IllegalAckError,
  applyAck,
  applyNack,
  classifyNack,
  createMessageRecord,
  createReceivedMessage,
  decodeCursor,
  encodeCursor,
  enqueue,
  expiresAt,
  isAckOverdue,
  isExpired,
  listMessage,
  markDaemonAck,
  markDelivered,
  markDispatching,
  markExpired,
  markFailed,
  markReplyReceived,
  markRetry,
  markUnknown,
  publicMessage,
  type RequestMessage,
} from "../src/core/messages.js";
import { MessageTransitionError } from "../src/core/state.js";

const BOT = "c915bfa1-c423-4deb-96f3-3552d45f0222";
const T0 = "2026-12-06T00:00:00.000Z";
const T1 = "2026-12-06T00:00:01.000Z";
const T2 = "2026-12-06T00:00:02.000Z";
const T3 = "2026-12-06T00:00:03.000Z";
const T4 = "2026-12-06T00:00:04.000Z";

function fresh(): RequestMessage {
  return createMessageRecord({
    id: "msg_0123456789ab",
    deviceId: "stub:a",
    input: { bot_id: BOT, body: "hello", subject: "CI", idempotency_key: "k1" },
    now: T0,
  });
}

function dispatching(): RequestMessage {
  return markDispatching(enqueue(fresh(), T1), T1);
}

describe("message records and acknowledgements", () => {
  it("creates an accepted record with the router acknowledgement", () => {
    const record = fresh();
    expect(record.state).toBe("accepted");
    expect(record.attempts).toBe(0);
    expect(record.acks).toEqual({ router_at: T0 });
    expect(record.created_at).toBe(T0);
  });

  it("queues, then dispatches with an attempt count", () => {
    const queued = enqueue(fresh(), T1);
    expect(queued.state).toBe("queued");
    const dispatchingRecord = markDispatching(queued, T2);
    expect(dispatchingRecord.state).toBe("dispatching");
    expect(dispatchingRecord.attempts).toBe(1);
  });

  it("distinguishes the daemon ACK from the Orca ACK", () => {
    const withDaemonAck = markDaemonAck(dispatching(), T2);
    // The daemon holding the frame is not delivery: the state must not move.
    expect(withDaemonAck.state).toBe("dispatching");
    expect(withDaemonAck.acks).toEqual({ router_at: T0, daemon_at: T2 });

    const delivered = markDelivered(withDaemonAck, { orca_message_id: "msg_0219ae473770", now: T3 });
    expect(delivered.state).toBe("delivered");
    expect(delivered.orca_message_id).toBe("msg_0219ae473770");
    expect(delivered.acks).toEqual({ router_at: T0, daemon_at: T2, orca_at: T3 });
  });

  it("rejects a daemon ACK when nothing was dispatched", () => {
    expect(() => markDaemonAck(enqueue(fresh(), T1), T2)).toThrow(IllegalAckError);
  });

  it("applyAck keeps the three stages apart", () => {
    expect(applyAck(fresh(), { stage: "router", now: T1 }).state).toBe("accepted");
    expect(applyAck(dispatching(), { stage: "daemon", now: T2 }).acks.daemon_at).toBe(T2);
    expect(() => applyAck(dispatching(), { stage: "orca", now: T2 })).toThrow(IllegalAckError);
    const delivered = applyAck(dispatching(), {
      stage: "orca",
      now: T3,
      orca_message_id: "msg_0219ae473770",
    });
    expect(delivered.state).toBe("delivered");
    // The Orca ACK implies the daemon had it.
    expect(delivered.acks.daemon_at).toBe(T3);
  });

  it("moves a request to reply_received on the first reply and only then", () => {
    const delivered = markDelivered(dispatching(), { orca_message_id: "msg_0219ae473770", now: T3 });
    const answered = markReplyReceived(delivered, T4);
    expect(answered.state).toBe("reply_received");
    // The answer is a message of its own now: the request holds no reply body.
    expect(answered).not.toHaveProperty("reply");
    // A reply is evidence of arrival, so it resolves every state a dispatched
    // message can be in — including an ack that never came.
    expect(markReplyReceived(dispatching(), T4).state).toBe("reply_received");
    expect(markReplyReceived(markUnknown(dispatching(), { reason: "x", now: T3 }), T4).state).toBe(
      "reply_received",
    );
    expect(markReplyReceived(markFailed(dispatching(), { reason: "x", now: T3 }), T4).state).toBe(
      "reply_received",
    );
    expect(markReplyReceived(markExpired(dispatching(), { reason: "ttl", now: T3 }), T4).state).toBe(
      "reply_received",
    );
    // Nothing was dispatched, so there is nothing a reply could answer.
    expect(() => markReplyReceived(fresh(), T4)).toThrow(MessageTransitionError);
    expect(() => markReplyReceived(enqueue(fresh(), T1), T4)).toThrow(MessageTransitionError);
  });

  it("retries back to queued and keeps the reason", () => {
    const retried = markRetry(dispatching(), { reason: "nack: daemon restarting", now: T2 });
    expect(retried.state).toBe("queued");
    expect(retried.last_error).toBe("nack: daemon restarting");
  });

  it("fails and expires only forward", () => {
    expect(markFailed(enqueue(fresh(), T1), { reason: "too many attempts", now: T2 }).state).toBe(
      "failed",
    );
    expect(markExpired(dispatching(), { reason: "ttl", now: T2 }).state).toBe("expired");
    const failed = markFailed(enqueue(fresh(), T1), { reason: "x", now: T2 });
    expect(() => markExpired(failed, { reason: "ttl", now: T3 })).toThrow(MessageTransitionError);
  });
});

describe("expiry", () => {
  it("expires at the TTL boundary, not before", () => {
    const record = fresh();
    expect(isExpired(record, { now: "2026-12-06T23:59:59.000Z", ttl_seconds: 86400 })).toBe(false);
    expect(isExpired(record, { now: "2026-12-07T00:00:00.000Z", ttl_seconds: 86400 })).toBe(true);
    expect(expiresAt(record, 86400)).toBe("2026-12-07T00:00:00.000Z");
  });
});

describe("nack classification (C-6/C-7)", () => {
  const MAX = 5;

  it("retries a retryable code while attempts remain, then fails", () => {
    expect(classifyNack({ code: "bot_list_failed", attempts: 1, maxAttempts: MAX })).toBe(
      "retryable",
    );
    const retried = applyNack(dispatching(), {
      code: "bot_list_failed",
      reason: "bot list failed",
      now: T2,
      maxAttempts: MAX,
    });
    expect(retried.state).toBe("queued");
    expect(retried.last_error).toBe("bot list failed");

    const atLimit = { ...dispatching(), attempts: MAX };
    expect(classifyNack({ code: "bot_list_failed", attempts: MAX, maxAttempts: MAX })).toBe(
      "exhausted",
    );
    expect(
      applyNack(atLimit, { code: "bot_list_failed", reason: "again", now: T2, maxAttempts: MAX })
        .state,
    ).toBe("failed");
  });

  it("treats unknown_outcome as 'delivered unknown' and never retries it", () => {
    expect(classifyNack({ code: "unknown_outcome", attempts: 1, maxAttempts: MAX })).toBe(
      "unknown",
    );
    const unknown = applyNack(dispatching(), {
      code: "unknown_outcome",
      reason: "orca orchestration send timed out",
      now: T2,
      maxAttempts: MAX,
    });
    expect(unknown.state).toBe("unknown");
    expect(unknown.last_error).toBe("orca orchestration send timed out");
    // Even at the attempt limit it stays unknown, not failed: nobody knows.
    expect(
      applyNack(
        { ...dispatching(), attempts: MAX },
        { code: "unknown_outcome", reason: "again", now: T3, maxAttempts: MAX },
      ).state,
    ).toBe("unknown");
  });

  it("treats dispatch_expired as expired, whatever the attempt count", () => {
    const expired = applyNack(dispatching(), {
      code: "dispatch_expired",
      reason: "dispatch expired at 2026-12-07T12:00:00Z",
      now: T2,
      maxAttempts: MAX,
    });
    expect(expired.state).toBe("expired");
    expect(classifyNack({ code: "dispatch_expired", attempts: 1, maxAttempts: MAX })).toBe(
      "expired",
    );
  });

  it("lets a reply resolve an unknown message but never leaves it otherwise", () => {
    const unknown = markUnknown(dispatching(), { reason: "cli_timeout", now: T2 });
    expect(unknown.state).toBe("unknown");
    expect(markReplyReceived(unknown, T3).state).toBe("reply_received");
    expect(() => markRetry(unknown, { reason: "retry?", now: T3 })).toThrow(
      MessageTransitionError,
    );
  });
});

describe("ack timeout (ACK loss)", () => {
  it("counts from the last activity, so the daemon ack restarts the clock", () => {
    const sent = markDispatching(enqueue(fresh(), T1), T1);
    expect(isAckOverdue(sent, { now: T2, timeout_seconds: 300 })).toBe(false);
    expect(isAckOverdue(sent, { now: "2026-12-06T00:05:00.000Z", timeout_seconds: 300 })).toBe(
      false,
    );
    expect(isAckOverdue(sent, { now: "2026-12-06T00:05:01.000Z", timeout_seconds: 300 })).toBe(
      true,
    );

    const taken = markDaemonAck(sent, "2026-12-06T00:04:00.000Z");
    expect(isAckOverdue(taken, { now: "2026-12-06T00:08:59.000Z", timeout_seconds: 300 })).toBe(
      false,
    );
    expect(isAckOverdue(taken, { now: "2026-12-06T00:09:00.000Z", timeout_seconds: 300 })).toBe(
      true,
    );
  });
});

describe("received messages (the Remote Inbox)", () => {
  const answer = () =>
    createReceivedMessage({
      id: "msg_aaaaaaaaaaaa",
      deviceId: "stub:a",
      replyTo: "msg_0123456789ab",
      kind: "progress",
      body: "half way",
      orcaMessageId: "msg_5d74b9d681cb",
      fromHandle: "orca_session_id:aaa",
      now: T4,
    });

  it("starts unread and carries the request it answers", () => {
    const record = answer();
    expect(record.direction).toBe("received");
    expect(record.reply_to).toBe("msg_0123456789ab");
    expect(record.kind).toBe("progress");
    expect(record.read).toBe(false);
    expect(publicMessage(record)).toEqual({
      message_id: "msg_aaaaaaaaaaaa",
      device_id: "stub:a",
      direction: "received",
      reply_to: "msg_0123456789ab",
      kind: "progress",
      body: "half way",
      read: false,
      orca_message_id: "msg_5d74b9d681cb",
      from_handle: "orca_session_id:aaa",
      created_at: T4,
      updated_at: T4,
    });
  });

  it("gives a request no embedded reply, and an inbox item only the six inbox fields", () => {
    const request = markReplyReceived(dispatching(), T4);
    const shape = publicMessage(request);
    expect(shape).toMatchObject({ message_id: request.id, direction: "sent", state: "reply_received" });
    expect(shape).not.toHaveProperty("reply");

    expect(listMessage(answer())).toEqual({
      message_id: "msg_aaaaaaaaaaaa",
      direction: "received",
      reply_to: "msg_0123456789ab",
      kind: "progress",
      body: "half way",
      created_at: T4,
      read: false,
    });
    // A request listed with direction: "sent" has no kind and is never unread.
    expect(listMessage(request)).toMatchObject({ direction: "sent", kind: null, read: null });
  });
});

describe("list_messages cursors", () => {
  it("round-trips the position it encodes", () => {
    const cursor = { seq: 42 };
    const raw = encodeCursor(cursor);
    expect(raw).toMatch(/^[A-Za-z0-9_-]+$/);
    expect(decodeCursor(raw)).toEqual({ ok: true, cursor });
  });

  it("refuses a cursor that this router cannot have issued", () => {
    for (const bad of [
      "",
      "not a cursor!",
      btoa("no number"),
      btoa("0"),
      btoa("-1"),
      btoa("1.5"),
      btoa("99999999999999999999"),
      "a",
      42,
      undefined,
    ]) {
      expect(decodeCursor(bad)).toMatchObject({ ok: false, code: "invalid_cursor" });
    }
  });
});
