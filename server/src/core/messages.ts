/**
 * Message records, the three acknowledgements, and the transitions the router
 * performs. Pure: ids and timestamps are passed in, so every branch is
 * testable without a runtime.
 *
 * One table holds two kinds of row:
 *
 *   sent      a request: Remote -> bot. It has the delivery lifecycle
 *             (state, attempts, acks) and an optional `reply_to` when the
 *             request itself answers another message.
 *   received  a bot's answer: it carries `reply_to` (the request it answers),
 *             `kind` (reply / progress / error) and `read` (Remote has seen
 *             it). It has no delivery state: the request it answers owns that.
 *
 * One request gets N answers (an answer, progress, an error), and each answer
 * is its own message with its own id — that is what makes the Remote Inbox the
 * record of what was said instead of a field on the request.
 *
 * ACK semantics are distinct on purpose:
 *   router   — the Durable Object stored the row (that is what `send_message`
 *              answers; nothing has been delivered yet)
 *   daemon   — the Local Daemon took the dispatch into its outbox
 *   orca     — the Orca CLI returned a messageId for `orchestration send`,
 *              i.e. the bot holds it (design F6: this is not completion)
 * The bot's answer is a separate message (`reply` frame), matched by requestId.
 */

import { STATES, type MessageState, transition } from "./state.js";

export interface Acknowledgments {
  /** Router accepted (durable). */
  router_at: string;
  /** Daemon took it into its outbox. */
  daemon_at?: string;
  /** Orca CLI returned a messageId. */
  orca_at?: string;
}

export type MessageDirection = "sent" | "received";

/** Labels a reply may carry (protocol/schema/reply.json, Local MCP `kind`). */
export const REPLY_KINDS = ["reply", "progress", "error"] as const;
export type ReplyKind = (typeof REPLY_KINDS)[number];

export function isReplyKind(value: unknown): value is ReplyKind {
  return typeof value === "string" && (REPLY_KINDS as readonly string[]).includes(value);
}

interface MessageBase {
  id: string;
  device_id: string;
  direction: MessageDirection;
  body: string;
  /** For a request, what it answers (optional); for a reply, what it answers. */
  reply_to?: string;
  created_at: string;
  updated_at: string;
}

/** A request: what Remote sent to a bot. */
export interface RequestMessage extends MessageBase {
  direction: "sent";
  bot_id: string;
  bot_name?: string;
  subject?: string;
  idempotency_key?: string;
  state: MessageState;
  attempts: number;
  orca_message_id?: string;
  last_error?: string;
  acks: Acknowledgments;
  /** Requests are not inbox items: `read` is always true (see listMessage). */
  read: boolean;
}

/** A bot's answer, kept as its own message (the Remote Inbox). */
export interface ReceivedMessage extends MessageBase {
  direction: "received";
  reply_to: string;
  kind: ReplyKind;
  read: boolean;
  /** The Orca message id of the answer itself, when the daemon has one. */
  orca_message_id?: string;
  from_handle?: string;
}

export type MessageRecord = RequestMessage | ReceivedMessage;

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
 * Build a request in `accepted`. Callers persist this BEFORE answering the
 * client: an accepted answer without a stored row would lose the request.
 */
export function createMessageRecord(message: NewMessage): RequestMessage {
  return {
    id: message.id,
    device_id: message.deviceId,
    direction: "sent",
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
    read: true,
    created_at: message.now,
    updated_at: message.now,
  };
}

export interface NewReceivedMessage {
  id: string;
  deviceId: string;
  /** The request this answer belongs to. */
  replyTo: string;
  kind: ReplyKind;
  body: string;
  orcaMessageId?: string;
  fromHandle?: string;
  now: string;
}

/**
 * Build an unanswered inbox message. It starts unread: the whole point of the
 * `read` flag is that Remote has not processed it yet, and `acknowledge` is the
 * only thing that flips it.
 */
export function createReceivedMessage(message: NewReceivedMessage): ReceivedMessage {
  return {
    id: message.id,
    device_id: message.deviceId,
    direction: "received",
    reply_to: message.replyTo,
    kind: message.kind,
    body: message.body,
    ...(message.orcaMessageId ? { orca_message_id: message.orcaMessageId } : {}),
    ...(message.fromHandle ? { from_handle: message.fromHandle } : {}),
    read: false,
    created_at: message.now,
    updated_at: message.now,
  };
}

/** accepted -> queued: the message is now eligible for its device. */
export function enqueue(record: RequestMessage, now: string): RequestMessage {
  return transition(record, STATES.QUEUED, { now });
}

/** queued|dispatching -> dispatching (a dispatch frame went out). */
export function markDispatching(record: RequestMessage, now: string): RequestMessage {
  return transition(record, STATES.DISPATCHING, {
    now,
    patch: { attempts: record.attempts + 1, last_error: undefined },
  });
}

/**
 * Daemon ACK: the device took the frame. The state stays `dispatching` — the
 * message is not delivered until the Orca CLI accepts it.
 */
export function markDaemonAck(record: RequestMessage, now: string): RequestMessage {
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
  record: RequestMessage,
  input: { orca_message_id: string; now: string },
): RequestMessage {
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
export function markRetry(
  record: RequestMessage,
  input: { reason: string; now: string },
): RequestMessage {
  return transition(record, STATES.QUEUED, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/** Any non-terminal -> failed. */
export function markFailed(
  record: RequestMessage,
  input: { reason: string; now: string },
): RequestMessage {
  return transition(record, STATES.FAILED, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/**
 * dispatching -> unknown: nobody can tell whether Orca got the message. It is
 * never resent automatically; only a reply resolves it (protocol/README).
 */
export function markUnknown(
  record: RequestMessage,
  input: { reason: string; now: string },
): RequestMessage {
  return transition(record, STATES.UNKNOWN, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/** Any non-terminal -> expired. */
export function markExpired(
  record: RequestMessage,
  input: { reason: string; now: string },
): RequestMessage {
  return transition(record, STATES.EXPIRED, {
    now: input.now,
    patch: { last_error: input.reason },
  });
}

/**
 * Mark the request as answered: the FIRST reply moves it to `reply_received`.
 * Later replies are new messages and leave the request alone — they must not
 * fail with `illegal_transition` (that is the old one-reply-per-request model).
 *
 * A reply is evidence that the message arrived, so it resolves `unknown`,
 * `failed` and `expired` too; `queued`/`accepted` never see one (nothing was
 * dispatched, so there is nothing to answer).
 */
export function markReplyReceived(record: RequestMessage, now: string): RequestMessage {
  return transition(record, STATES.REPLY_RECEIVED, { now });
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
  record: RequestMessage,
  ack: { stage: AckStage; now: string; orca_message_id?: string },
): RequestMessage {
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
  record: RequestMessage,
  nack: { code: string; reason: string; now: string; maxAttempts: number },
): RequestMessage {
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
  record: RequestMessage,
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
  record: RequestMessage,
  input: { now: string; timeout_seconds: number },
): boolean {
  const updated = Date.parse(record.updated_at);
  const now = Date.parse(input.now);
  if (Number.isNaN(updated) || Number.isNaN(now)) return false;
  return now - updated >= input.timeout_seconds * 1000;
}

export function expiresAt(record: RequestMessage, ttlSeconds: number): string | null {
  const created = Date.parse(record.created_at);
  if (Number.isNaN(created)) return null;
  return new Date(created + ttlSeconds * 1000).toISOString();
}

/**
 * The wire shape of one message (MCP `structuredContent.message` and
 * `get_message`). A request carries its lifecycle; a received message carries
 * `reply_to`, `kind` and `read` — there is no embedded `reply` field anymore,
 * because the answer is a message of its own.
 */
export function publicMessage(record: MessageRecord): Record<string, unknown> {
  if (record.direction === "received") {
    return {
      message_id: record.id,
      device_id: record.device_id,
      direction: "received",
      reply_to: record.reply_to,
      kind: record.kind,
      body: record.body,
      read: record.read,
      orca_message_id: record.orca_message_id ?? null,
      from_handle: record.from_handle ?? null,
      created_at: record.created_at,
      updated_at: record.updated_at,
    };
  }
  return {
    message_id: record.id,
    device_id: record.device_id,
    direction: "sent",
    bot_id: record.bot_id,
    bot_name: record.bot_name ?? null,
    subject: record.subject ?? null,
    body: record.body,
    reply_to: record.reply_to ?? null,
    state: record.state,
    attempts: record.attempts,
    orca_message_id: record.orca_message_id ?? null,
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

/**
 * One `list_messages` item. The inbox shape is deliberately small: the caller
 * reads the body and decides whether it has processed the message (then
 * `acknowledge`s it). A request listed with `direction: "sent"` has no kind and
 * is never unread, so both are null — its delivery state lives in
 * `get_message_status`.
 */
export function listMessage(record: MessageRecord): Record<string, unknown> {
  return {
    message_id: record.id,
    direction: record.direction,
    reply_to: record.reply_to ?? null,
    kind: record.direction === "received" ? record.kind : null,
    body: record.body,
    created_at: record.created_at,
    read: record.direction === "received" ? record.read : null,
  };
}

/** `msg_` + 12 hex chars, the same shape Orca prints for its own messages. */
export function newMessageId(): string {
  const bytes = new Uint8Array(6);
  crypto.getRandomValues(bytes);
  const hex = [...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("");
  return `msg_${hex}`;
}

// ---------------------------------------------------------------- cursors

export interface MessageCursor {
  /**
   * The SQLite rowid of the last message the caller saw. Insertion order is
   * the list order: messages are never deleted, and two messages may share a
   * millisecond, so a timestamp is not a position.
   */
  seq: number;
}

/**
 * A cursor is opaque to the caller: base64url of the position `list_messages`
 * stopped at. The order is insertion order (rowid), so a page boundary can
 * neither skip nor repeat a message.
 */
export function encodeCursor(cursor: MessageCursor): string {
  return toBase64Url(String(cursor.seq));
}

export type CursorResult =
  | { ok: true; cursor: MessageCursor }
  | { ok: false; code: "invalid_cursor"; message: string };

/** Decode a cursor, or say why it cannot be used (never guess). */
export function decodeCursor(raw: unknown): CursorResult {
  if (raw === undefined || raw === null || raw === "") {
    return {
      ok: false,
      code: "invalid_cursor",
      message: "cursor must be a value returned by list_messages.",
    };
  }
  if (typeof raw !== "string") {
    return { ok: false, code: "invalid_cursor", message: "cursor must be a string." };
  }
  const decoded = fromBase64Url(raw);
  if (decoded === null || !/^[1-9][0-9]{0,15}$/.test(decoded)) {
    return {
      ok: false,
      code: "invalid_cursor",
      message: "cursor is not a value this router issued.",
    };
  }
  return { ok: true, cursor: { seq: Number(decoded) } };
}

function toBase64Url(value: string): string {
  return btoa(value).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function fromBase64Url(value: string): string | null {
  if (!/^[A-Za-z0-9_-]+$/.test(value)) return null;
  const padded = value.replace(/-/g, "+").replace(/_/g, "/");
  const remainder = padded.length % 4;
  if (remainder === 1) return null;
  try {
    return atob(padded + "=".repeat((4 - remainder) % 4));
  } catch {
    return null;
  }
}
