/**
 * Message records, the three acknowledgements, and the transitions the router
 * performs. Pure: ids and timestamps are passed in, so every branch is
 * testable without a runtime.
 *
 * ACK semantics are distinct on purpose:
 *   router   — the Durable Object stored the row (that is what `send_message`
 *              answers; nothing has been delivered yet)
 *   daemon   — the Local Daemon took the dispatch into its outbox
 *   orca     — the Orca CLI returned a messageId for `orchestration send`,
 *              i.e. the bot holds it (design F6: this is not completion)
 * The bot's answer is a separate event (`reply`), matched by requestId.
 */

import { STATES, type MessageState, transition } from "./state.js";

export interface ReplyRecord {
  orca_message_id: string;
  body: string;
  from_handle: string;
  received_at: string;
}

export interface Acknowledgments {
  /** Router accepted (durable). */
  router_at: string;
  /** Daemon took it into its outbox. */
  daemon_at?: string;
  /** Orca CLI returned a messageId. */
  orca_at?: string;
}

export interface MessageRecord {
  id: string;
  device_id: string;
  bot_id: string;
  bot_name?: string;
  subject?: string;
  body: string;
  reply_to?: string;
  idempotency_key?: string;
  state: MessageState;
  attempts: number;
  orca_message_id?: string;
  last_error?: string;
  reply?: ReplyRecord;
  acks: Acknowledgments;
  created_at: string;
  updated_at: string;
}

export const DEFAULT_TTL_SECONDS = 24 * 60 * 60;
export const DEFAULT_MAX_ATTEMPTS = 5;
export const DEFAULT_DISPATCH_BATCH = 20;
/**
 * How long a `dispatching` row may stay without any ack before the alarm
 * re-queues it. It must stay larger than the daemon's own send timeout
 * (default 120s), otherwise a slow but legitimate CLI run is retried in
 * parallel.
 */
export const DEFAULT_ACK_TIMEOUT_SECONDS = 5 * 60;

export interface NewMessage {
  id: string;
  deviceId: string;
  input: {
    bot_id: string;
    bot_name?: string;
    subject?: string;
    body: string;
    reply_to?: string;
    idempotency_key?: string;
  };
  now: string;
}

/**
 * Build a record in `accepted`. Callers persist this BEFORE answering the
 * client: an accepted answer without a stored row would lose the request.
 */
export function createMessageRecord(message: NewMessage): MessageRecord {
  return {
    id: message.id,
    device_id: message.deviceId,
    bot_id: message.input.bot_id,
    ...(message.input.bot_name ? { bot_name: message.input.bot_name } : {}),
    ...(message.input.subject ? { subject: message.input.subject } : {}),
    body: message.input.body,
    ...(message.input.reply_to ? { reply_to: message.input.reply_to } : {}),
    ...(message.input.idempotency_key
      ? { idempotency_key: message.input.idempotency_key }
      : {}),
    state: STATES.ACCEPTED,
    attempts: 0,
    acks: { router_at: message.now },
    created_at: message.now,
    updated_at: message.now,
  };
}

/** accepted -> queued: the message is now eligible for its device. */
export function enqueue(record: MessageRecord, now: string): MessageRecord {
  return transition(record, STATES.QUEUED, { now });
}

/** queued|dispatching -> dispatching (a dispatch frame went out). */
export function markDispatching(record: MessageRecord, now: string): MessageRecord {
  return transition(record, STATES.DISPATCHING, {
    now,
    patch: { attempts: record.attempts + 1, last_error: undefined },
  });
}

/**
 * Daemon ACK: the device took the frame. The state stays `dispatching` — the
 * message is not delivered until the Orca CLI accepts it.
 */
export function markDaemonAck(record: MessageRecord, now: string): MessageRecord {
  if (record.state !== STATES.DISPATCHING) {
    throw new IllegalAckError(`daemon ack is only valid while dispatching (state: ${record.state})`, {
      from: record.state,
      stage: "daemon",
    });
  }
  return {
    ...record,
    acks: { ...record.acks, daemon_at: now },
    updated_at: now,
  };
}

/** dispatching -> delivered: the Orca CLI accepted the send. */
export function markDelivered(
  record: MessageRecord,
  input: { orca_message_id: string; now: string },
): MessageRecord {
  return transition(record, STATES.DELIVERED, {
    now: input.now,
    patch: {
      orca_message_id: input.orca_message_id,
      last_error: undefined,
      acks: {
        ...record.acks,
        daemon_at: record.acks.daemon_at ?? input.now,
        orca_at: input.now,
      },
    },
  });
}

/** dispatching -> queued for a retry (NACK, timeout, socket gone). */
export function markRetry(record: MessageRecord, input: { reason: string; now: string }): MessageRecord {
  return transition(record, STATES.QUEUED, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/** Any non-terminal -> failed. */
export function markFailed(record: MessageRecord, input: { reason: string; now: string }): MessageRecord {
  return transition(record, STATES.FAILED, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/**
 * dispatching -> unknown: nobody can tell whether Orca got the message. It is
 * never resent automatically; only a reply resolves it (protocol/README).
 */
export function markUnknown(record: MessageRecord, input: { reason: string; now: string }): MessageRecord {
  return transition(record, STATES.UNKNOWN, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/** Any non-terminal -> expired. */
export function markExpired(
  record: MessageRecord,
  input: { reason: string; now: string },
): MessageRecord {
  return transition(record, STATES.EXPIRED, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/**
 * delivered -> reply_received. The reply is matched by requestId, which is the
 * Orca messageId the daemon got from `orchestration send`.
 */
export function markReplyReceived(
  record: MessageRecord,
  input: ReplyRecord & { now: string },
): MessageRecord {
  const { now, ...reply } = input;
  return transition(record, STATES.REPLY_RECEIVED, {
    now,
    patch: {
      reply: {
        orca_message_id: reply.orca_message_id,
        body: reply.body,
        from_handle: reply.from_handle,
        received_at: reply.received_at,
      },
    },
  });
}

export type AckStage = "router" | "daemon" | "orca";

export class IllegalAckError extends Error {
  readonly from: MessageState;
  readonly stage: AckStage;

  constructor(message: string, details: { from: MessageState; stage: AckStage }) {
    super(message);
    this.name = "IllegalAckError";
    this.from = details.from;
    this.stage = details.stage;
  }
}

/**
 * Apply one acknowledgement. Keeping the three stages in one function is what
 * makes the distinction explicit (and testable) instead of three ad-hoc
 * handlers in the DO.
 */
export function applyAck(
  record: MessageRecord,
  ack: { stage: AckStage; now: string; orca_message_id?: string },
): MessageRecord {
  switch (ack.stage) {
    case "router":
      // The router ACK is the persisted row itself (`send_message` answers it).
      // Replaying it changes nothing.
      return record;
    case "daemon":
      return markDaemonAck(record, ack.now);
    case "orca":
      if (!ack.orca_message_id) {
        throw new IllegalAckError("orca ack needs orca_message_id", {
          from: record.state,
          stage: "orca",
        });
      }
      return markDelivered(record, { orca_message_id: ack.orca_message_id, now: ack.now });
  }
}

/**
 * Nack codes that mean "the daemon cannot tell whether the message left".
 * protocol/README §nack.code is the contract for this list.
 */
export const UNKNOWN_OUTCOME_CODES: readonly string[] = ["unknown_outcome"];

/** Nack codes that mean the message's deadline passed before it was delivered. */
export const EXPIRED_NACK_CODES: readonly string[] = ["dispatch_expired"];

export type NackClass = "retryable" | "unknown" | "expired" | "exhausted";

/**
 * Classify one nack by its code (the reason is only for humans).
 * `exhausted` is the retryable class at the attempt limit.
 */
export function classifyNack(input: {
  code: string;
  attempts: number;
  maxAttempts: number;
}): NackClass {
  if (EXPIRED_NACK_CODES.includes(input.code)) return "expired";
  if (UNKNOWN_OUTCOME_CODES.includes(input.code)) return "unknown";
  return input.attempts >= input.maxAttempts ? "exhausted" : "retryable";
}

/**
 * Apply one nack. The code picks the state; `reason` is only kept as
 * `last_error`. Before C-6 the code was discarded and every nack was retried,
 * including `unknown_outcome`, which the daemon refuses to resend.
 */
export function applyNack(
  record: MessageRecord,
  nack: { code: string; reason: string; now: string; maxAttempts: number },
): MessageRecord {
  const reason = nack.reason || `nack: ${nack.code}`;
  switch (classifyNack({ code: nack.code, attempts: record.attempts, maxAttempts: nack.maxAttempts })) {
    case "unknown":
      return markUnknown(record, { reason, now: nack.now });
    case "expired":
      return markExpired(record, { reason, now: nack.now });
    case "exhausted":
      return markFailed(record, { reason, now: nack.now });
    case "retryable":
      return markRetry(record, { reason, now: nack.now });
  }
}

/** Expiry decision, pure so the alarm handler stays thin. */
export function isExpired(
  record: MessageRecord,
  input: { now: string; ttl_seconds: number },
): boolean {
  const created = Date.parse(record.created_at);
  const now = Date.parse(input.now);
  if (Number.isNaN(created) || Number.isNaN(now)) return false;
  return now - created >= input.ttl_seconds * 1000;
}

/**
 * ACK-loss decision: a `dispatching` row whose last activity (`updated_at`) is
 * older than the ack timeout never got its daemon or orca ack. A daemon-stage
 * ack refreshes `updated_at`, so the clock restarts when the daemon takes the
 * frame over.
 */
export function isAckOverdue(
  record: MessageRecord,
  input: { now: string; timeout_seconds: number },
): boolean {
  const updated = Date.parse(record.updated_at);
  const now = Date.parse(input.now);
  if (Number.isNaN(updated) || Number.isNaN(now)) return false;
  return now - updated >= input.timeout_seconds * 1000;
}

export function expiresAt(record: MessageRecord, ttlSeconds: number): string | null {
  const created = Date.parse(record.created_at);
  if (Number.isNaN(created)) return null;
  return new Date(created + ttlSeconds * 1000).toISOString();
}

/**
 * The wire shape of a message (MCP `structuredContent.message` and the rows
 * `list_messages` returns). Pure, so the contract can be pinned by a test.
 */
export function publicMessage(record: MessageRecord): Record<string, unknown> {
  return {
    message_id: record.id,
    device_id: record.device_id,
    bot_id: record.bot_id,
    bot_name: record.bot_name ?? null,
    subject: record.subject ?? null,
    body: record.body,
    reply_to: record.reply_to ?? null,
    state: record.state,
    attempts: record.attempts,
    orca_message_id: record.orca_message_id ?? null,
    reply: record.reply
      ? {
          orca_message_id: record.reply.orca_message_id,
          body: record.reply.body,
          from_handle: record.reply.from_handle,
          received_at: record.reply.received_at,
        }
      : null,
    acks: {
      router_at: record.acks.router_at,
      daemon_at: record.acks.daemon_at ?? null,
      orca_at: record.acks.orca_at ?? null,
    },
    last_error: record.last_error ?? null,
    created_at: record.created_at,
    updated_at: record.updated_at,
  };
}
