/**
 * Message state machine. Pure: no I/O, no clock, no ids.
 *
 * This graph describes a request (Remote -> bot). A reply is its own message
 * (`direction: "received"`) and has no delivery state of its own.
 *
 *   accepted -> queued -> dispatching -> delivered -> reply_received
 *        \         \           \  ^          \
 *         \         \           v  |(retry)   \
 *          \         \        queued            \
 *           `---------`----------`-------`-------`--> unknown / failed / expired
 *
 * `reply_received` is reachable from every state a dispatched message can be
 * in: a reply is evidence that the message arrived, so it resolves `unknown`,
 * `failed` and `expired` too. Only the first reply moves the request; later
 * replies are new messages and do not transition it again.
 */

export const MESSAGE_STATES = [
  "accepted",
  "queued",
  "dispatching",
  "delivered",
  "reply_received",
  "unknown",
  "failed",
  "expired",
] as const;

export type MessageState = (typeof MESSAGE_STATES)[number];

export const STATES = {
  ACCEPTED: "accepted",
  QUEUED: "queued",
  DISPATCHING: "dispatching",
  DELIVERED: "delivered",
  REPLY_RECEIVED: "reply_received",
  UNKNOWN: "unknown",
  FAILED: "failed",
  EXPIRED: "expired",
} as const satisfies Record<string, MessageState>;

/**
 * States with no further attempt: nothing is dispatched from them. `failed` and
 * `expired` may still be resolved by a reply (evidence that the message
 * arrived), which is not an attempt — see TRANSITIONS and protocol/README.
 */
export const TERMINAL_STATES: readonly MessageState[] = [
  "reply_received",
  "unknown",
  "failed",
  "expired",
];

export const TRANSITIONS: Readonly<Record<MessageState, readonly MessageState[]>> = {
  accepted: ["queued", "failed", "expired"],
  queued: ["dispatching", "failed", "expired"],
  // dispatching -> queued is the retry path when the daemon NACKs or the
  // socket dies between the frame and the ACK. dispatching -> unknown is the
  // path where nobody knows whether the message left (protocol/README).
  // dispatching -> reply_received is a reply that beat its Orca ack (ACK loss).
  dispatching: ["delivered", "queued", "unknown", "failed", "expired", "reply_received"],
  delivered: ["reply_received", "failed", "expired"],
  // A reply is evidence that the message arrived, so it may resolve an
  // unknown outcome, a refusal and an expiry. Nothing else leaves them.
  unknown: ["reply_received"],
  reply_received: [],
  failed: ["reply_received"],
  expired: ["reply_received"],
};

export class MessageTransitionError extends Error {
  readonly code: "unknown_state" | "illegal_transition";
  readonly from: string;
  readonly to: string;

  constructor(
    message: string,
    details: { code: "unknown_state" | "illegal_transition"; from: string; to: string },
  ) {
    super(message);
    this.name = "MessageTransitionError";
    this.code = details.code;
    this.from = details.from;
    this.to = details.to;
  }
}

export function isMessageState(value: unknown): value is MessageState {
  return typeof value === "string" && (MESSAGE_STATES as readonly string[]).includes(value);
}

export function canTransition(from: MessageState, to: MessageState): boolean {
  const allowed = TRANSITIONS[from];
  return Array.isArray(allowed) && allowed.includes(to);
}

export function assertTransition(from: MessageState, to: MessageState): void {
  if (!isMessageState(from)) {
    throw new MessageTransitionError(`unknown state: ${String(from)}`, {
      code: "unknown_state",
      from: String(from),
      to,
    });
  }
  if (!canTransition(from, to)) {
    throw new MessageTransitionError(`illegal transition ${from} -> ${to}`, {
      code: "illegal_transition",
      from,
      to,
    });
  }
}

export function isTerminal(state: MessageState): boolean {
  return TERMINAL_STATES.includes(state);
}

/**
 * Apply a transition and return a new record; never mutates the input.
 * Callers pass `now` so tests pin timestamps.
 */
export function transition<T extends { state: MessageState; updated_at: string }>(
  record: T,
  to: MessageState,
  context: { now: string; patch?: Partial<T> },
): T {
  assertTransition(record.state, to);
  assertTimestamp(context.now, "now");
  return {
    ...record,
    ...(context.patch ?? {}),
    state: to,
    updated_at: context.now,
  };
}

export function assertTimestamp(value: unknown, label: string): asserts value is string {
  if (typeof value !== "string" || Number.isNaN(Date.parse(value))) {
    throw new TypeError(`${label} must be an ISO-8601 timestamp`);
  }
}
