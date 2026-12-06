import { describe, expect, it } from "vitest";

import {
  MESSAGE_STATES,
  MessageTransitionError,
  TRANSITIONS,
  assertTransition,
  canTransition,
  isTerminal,
  transition,
} from "../src/core/state.js";

const record = {
  id: "msg_000000000001",
  state: "accepted" as const,
  attempts: 0,
  updated_at: "2026-12-06T00:00:00.000Z",
};

describe("message state machine", () => {
  it("allows every declared transition", () => {
    for (const from of MESSAGE_STATES) {
      for (const to of TRANSITIONS[from]) {
        expect(canTransition(from, to), `${from} -> ${to}`).toBe(true);
      }
    }
  });

  it("walks the happy path accepted -> queued -> dispatching -> delivered -> reply_received", () => {
    let current = transition(record, "queued", { now: "2026-12-06T00:00:01.000Z" });
    current = transition(current, "dispatching", {
      now: "2026-12-06T00:00:02.000Z",
      patch: { attempts: 1 },
    });
    current = transition(current, "delivered", { now: "2026-12-06T00:00:03.000Z" });
    current = transition(current, "reply_received", { now: "2026-12-06T00:00:04.000Z" });
    expect(current.state).toBe("reply_received");
    expect(current.attempts).toBe(1);
    expect(current.updated_at).toBe("2026-12-06T00:00:04.000Z");
  });

  it("allows the failure branches from every non-terminal state", () => {
    expect(canTransition("accepted", "failed")).toBe(true);
    expect(canTransition("queued", "expired")).toBe(true);
    expect(canTransition("dispatching", "failed")).toBe(true);
    expect(canTransition("dispatching", "queued")).toBe(true);
    expect(canTransition("delivered", "expired")).toBe(true);
  });

  it("rejects illegal transitions with a typed error", () => {
    expect(() => assertTransition("accepted", "delivered")).toThrow(MessageTransitionError);
    try {
      assertTransition("queued", "reply_received");
      expect.unreachable();
    } catch (error) {
      const typed = error as MessageTransitionError;
      expect(typed.code).toBe("illegal_transition");
      expect(typed.from).toBe("queued");
      expect(typed.to).toBe("reply_received");
    }
  });

  it("rejects leaving a terminal state", () => {
    // A reply is not an attempt: it may resolve failed / expired (evidence that
    // the message arrived after all), but it is the only way out.
    expect(TRANSITIONS.failed).toEqual(["reply_received"]);
    expect(TRANSITIONS.expired).toEqual(["reply_received"]);
    expect(TRANSITIONS.reply_received).toHaveLength(0);
    for (const terminal of ["reply_received", "failed", "expired"] as const) {
      expect(isTerminal(terminal)).toBe(true);
    }
    expect(() => transition({ ...record, state: "failed" }, "queued", { now: record.updated_at })).toThrow(
      MessageTransitionError,
    );
  });

  it("rejects an unknown state and a bad timestamp", () => {
    try {
      assertTransition("nope" as never, "queued");
      expect.unreachable();
    } catch (error) {
      expect((error as MessageTransitionError).code).toBe("unknown_state");
    }
    expect(() => transition(record, "queued", { now: "yesterday" })).toThrow(TypeError);
  });

  it("never mutates the record it was given", () => {
    const before = JSON.stringify(record);
    transition(record, "queued", { now: "2026-12-06T00:00:01.000Z" });
    expect(JSON.stringify(record)).toBe(before);
  });
});
