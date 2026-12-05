import { describe, expect, it } from "vitest";

import {
  IllegalAckError,
  applyAck,
  applyNack,
  classifyNack,
  createMessageRecord,
  enqueue,
  expiresAt,
  isAckOverdue,
  isExpired,
  markDaemonAck,
  markDelivered,
  markDispatching,
  markExpired,
  markFailed,
  markReplyReceived,
  markRetry,
  markUnknown,
  type MessageRecord,
} from "../src/core/messages.js";
import { MessageTransitionError } from "../src/core/state.js";

const BOT = "c915bfa1-c423-4deb-96f3-3552d45f0222";
const T0 = "2026-12-06T00:00:00.000Z";
const T1 = "2026-12-06T00:00:01.000Z";
const T2 = "2026-12-06T00:00:02.000Z";
const T3 = "2026-12-06T00:00:03.000Z";
const T4 = "2026-12-06T00:00:04.000Z";

function fresh(): MessageRecord {
  return createMessageRecord({
    id: "msg_0123456789ab",
    deviceId: "stub:a",
    input: { bot_id: BOT, body: "hello", subject: "CI", idempotency_key: "k1" },
    now: T0,
  });
}

function dispatching(): MessageRecord {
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

  it("records a reply only after delivery", () => {
    const delivered = markDelivered(dispatching(), { orca_message_id: "msg_0219ae473770", now: T3 });
    const answered = markReplyReceived(delivered, {
      orca_message_id: "msg_5d74b9d681cb",
      body: "done",
      from_handle: "orca_session_id:aaa",
      received_at: T4,
      now: T4,
    });
    expect(answered.state).toBe("reply_received");
    expect(answered.reply).toEqual({
      orca_message_id: "msg_5d74b9d681cb",
      body: "done",
      from_handle: "orca_session_id:aaa",
      received_at: T4,
    });
    expect(() =>
      markReplyReceived(dispatching(), {
        orca_message_id: "x",
        body: "too early",
        from_handle: "",
        received_at: T4,
        now: T4,
      }),
    ).toThrow(MessageTransitionError);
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
    const answered = markReplyReceived(unknown, {
      orca_message_id: "msg_0219ae473770",
      body: "late answer",
      from_handle: "orca_session_id:aaa",
      received_at: T3,
      now: T3,
    });
    expect(answered.state).toBe("reply_received");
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
