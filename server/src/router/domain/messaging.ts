/**
 * Messages: the record, send validation, retention, idempotency and cursors.
 * Pure: ids and timestamps are passed in.
 *
 * Delivery is one thing: a message is stored in the recipient Agent's inbox,
 * and that is when it is delivered. The only state after that is whether the
 * recipient acknowledged it (`state`). There is no queue, no attempt count and
 * no expiry state: a message is either retained (younger than the retention
 * period) or gone.
 *
 * A message is not a log, so it carries no severity and no category. Who sent it
 * and which message it answers are the whole of its shape.
 *
 * The store combines cumulative acknowledgement and individual read receipts.
 * This module and the tools see the resulting read state.
 */

import { failure, utf8Length, type Failure } from "../../contract/failure.js";
export { failure, utf8Length, type Failure };

import {
  formatAgentRef,
  isAgentId,
  isDeviceId,
  parseAgentRef,
  type AgentRef,
  type Sender,
} from "../../contract/agent.js";

export const MAX_BODY_BYTES = 64 * 1024;
export const MAX_SUBJECT_LENGTH = 200;
export const MAX_IDEMPOTENCY_KEY_LENGTH = 200;

export interface MessageRecord {
  /** Insertion position (AUTOINCREMENT); absent until stored. */
  seq?: number;
  id: string;
  /** The Agent that sent it, or the device itself. */
  from: Sender;
  /** Always an Agent: a device has no inbox to receive into. */
  to: AgentRef;
  subject?: string;
  body: string;
  /** The message this one answers, if any. A reference, not a permission. */
  reply_to?: string;
  /** The first message of the conversation (its own id when it starts one). */
  thread_id: string;
  idempotency_key?: string;
  /** Has the recipient acknowledged it? Computed by the store's read model. */
  read: boolean;
  /** Has the recipient's device notified it? Computed by the store's notify model. */
  notified: boolean;
  created_at: string;
}

export interface SendInput {
  to: AgentRef;
  body: string;
  subject?: string;
  reply_to?: string;
  idempotency_key?: string;
}

const MESSAGE_ID_PATTERN = /^msg_[0-9a-f]{12,}$/i;

/** Message ids the relay mints: `msg_` + at least 12 hex characters. */
export function isMessageId(value: unknown): value is string {
  return typeof value === "string" && MESSAGE_ID_PATTERN.test(value);
}

/**
 * Validate `send_message` arguments. The sender is not an argument: it is the
 * caller, known from the connection (an Agent the device declared, or the
 * device itself).
 */
export function validateSendInput(args: Record<string, unknown>): { ok: true; value: SendInput } | Failure {
  const to = parseAgentRef(args.to);
  if (!to) {
    return failure(
      "invalid_to",
      'to must be an agent address "<device_id>/<agent_id>" as list_agents returns it.',
      400,
    );
  }
  if (typeof args.body !== "string" || args.body.trim() === "") {
    return failure("empty_body", "body is required.", 400);
  }
  if (utf8Length(args.body) > MAX_BODY_BYTES) {
    return failure("body_too_large", `body must be at most ${MAX_BODY_BYTES} bytes.`, 413);
  }
  if (args.subject !== undefined && typeof args.subject !== "string") {
    return failure("invalid_subject", "subject must be a string.", 400);
  }
  if (typeof args.subject === "string" && args.subject.length > MAX_SUBJECT_LENGTH) {
    return failure("invalid_subject", `subject must be at most ${MAX_SUBJECT_LENGTH} characters.`, 400);
  }
  if (args.reply_to !== undefined && !isMessageId(args.reply_to)) {
    return failure("invalid_reply_to", "reply_to must be a message id (msg_...).", 400);
  }
  if (args.idempotency_key !== undefined) {
    if (typeof args.idempotency_key !== "string" || args.idempotency_key.trim() === "") {
      return failure("invalid_idempotency_key", "idempotency_key must be a non-empty string.", 400);
    }
    if (args.idempotency_key.length > MAX_IDEMPOTENCY_KEY_LENGTH) {
      return failure(
        "invalid_idempotency_key",
        `idempotency_key must be at most ${MAX_IDEMPOTENCY_KEY_LENGTH} characters.`,
        400,
      );
    }
  }
  const replyTo = typeof args.reply_to === "string" ? args.reply_to : undefined;
  return {
    ok: true,
    value: {
      to,
      body: args.body,
      ...(typeof args.subject === "string" && args.subject !== "" ? { subject: args.subject } : {}),
      ...(replyTo ? { reply_to: replyTo } : {}),
      ...(typeof args.idempotency_key === "string" ? { idempotency_key: args.idempotency_key } : {}),
    },
  };
}

export function createMessage(input: {
  id: string;
  from: Sender;
  send: SendInput;
  /** The thread of the message `reply_to` names, when it exists. */
  parentThreadId?: string;
  now: string;
}): MessageRecord {
  return {
    id: input.id,
    from: input.from,
    to: input.send.to,
    ...(input.send.subject ? { subject: input.send.subject } : {}),
    body: input.send.body,
    ...(input.send.reply_to ? { reply_to: input.send.reply_to } : {}),
    thread_id: input.parentThreadId ?? input.id,
    ...(input.send.idempotency_key ? { idempotency_key: input.send.idempotency_key } : {}),
    read: false,
    notified: false,
    created_at: input.now,
  };
}

// ---------------------------------------------------------------- retention

/**
 * Is a message still kept? Inclusive: a message exactly `retentionSeconds` old
 * is retained, one millisecond later it is not. Every read path uses this (or
 * `retentionCutoff`, which is the same rule as a SQL bound), so whether the
 * lazy deletion has run yet never changes what a caller sees.
 */
export function isRetained(createdAt: string, now: string, retentionSeconds: number): boolean {
  const elapsedMs = Date.parse(now) - Date.parse(createdAt);
  if (Number.isNaN(elapsedMs)) return false;
  return elapsedMs <= retentionSeconds * 1000;
}

/**
 * The oldest `created_at` that is still retained, as an ISO string. A row is
 * retained exactly when `created_at >= cutoff` (ISO strings from
 * `toISOString()` compare in time order).
 */
export function retentionCutoff(now: string, retentionSeconds: number): string {
  return new Date(Date.parse(now) - retentionSeconds * 1000).toISOString();
}

// -------------------------------------------------------------- idempotency

/** Fields that change what would be delivered; a replay must match all of them. */
function fingerprint(value: {
  to_device: string;
  to_agent: string;
  subject?: string;
  body: string;
  reply_to?: string;
}): string {
  return JSON.stringify([
    value.to_device,
    value.to_agent,
    value.subject ?? "",
    value.body,
    value.reply_to ?? "",
  ]);
}

/**
 * Same key, same content: replay the stored message. Same key, different
 * content: a conflict, never an overwrite. The caller has already discarded an
 * existing row that is no longer retained (a key whose message expired is free
 * again). A key belongs to one sender: an Agent's key and its device's key are
 * separate.
 */
export function decideIdempotency(
  existing: MessageRecord | null,
  incoming: SendInput,
): "create" | "replay" | "conflict" {
  if (!incoming.idempotency_key || !existing) return "create";
  const same =
    fingerprint({
      to_device: existing.to.device_id,
      to_agent: existing.to.agent_id,
      ...(existing.subject ? { subject: existing.subject } : {}),
      body: existing.body,
      ...(existing.reply_to ? { reply_to: existing.reply_to } : {}),
    }) ===
    fingerprint({
      to_device: incoming.to.device_id,
      to_agent: incoming.to.agent_id,
      ...(incoming.subject ? { subject: incoming.subject } : {}),
      body: incoming.body,
      ...(incoming.reply_to ? { reply_to: incoming.reply_to } : {}),
    });
  return same ? "replay" : "conflict";
}

// ------------------------------------------------------------------- views

/**
 * The message's state: delivered (in the inbox, the device has not notified it
 * yet), notified (the device told its Agent), read (the Agent acknowledged it).
 */
export function publicState(record: MessageRecord): "delivered" | "notified" | "read" {
  return record.read ? "read" : record.notified ? "notified" : "delivered";
}

/**
 * One message as the tools return it. `from` is the tagged sender, so a reader
 * never has to guess from a string whether an Agent or its device wrote it; `to`
 * is an Agent address. `state` is `delivered` once it is in the inbox (always,
 * for a stored message) and `read` once the recipient acknowledged it.
 */
export function publicMessage(record: MessageRecord): Record<string, unknown> {
  return {
    message_id: record.id,
    from:
      record.from.kind === "agent"
        ? { kind: "agent", device_id: record.from.device_id, agent_id: record.from.agent_id }
        : { kind: "device", device_id: record.from.device_id },
    to: formatAgentRef(record.to),
    subject: record.subject ?? null,
    body: record.body,
    reply_to: record.reply_to ?? null,
    thread_id: record.thread_id,
    state: publicState(record),
    created_at: record.created_at,
  };
}

/** `msg_` + 12 hex chars, the same shape Orca prints for its own messages. */
export function newMessageId(): string {
  const bytes = new Uint8Array(6);
  crypto.getRandomValues(bytes);
  return `msg_${[...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("")}`;
}

// ----------------------------------------------------------------- cursors

/**
 * A cursor is opaque to the caller: base64url of the `seq` a page stopped at.
 * `seq` is an AUTOINCREMENT key, so it is never reused after deletions and a
 * page boundary can neither skip nor repeat a message.
 */
export function encodeCursor(seq: number): string {
  return btoa(String(seq)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export function decodeCursor(raw: unknown): { ok: true; seq: number } | Failure {
  if (typeof raw !== "string" || !/^[A-Za-z0-9_-]+$/.test(raw)) {
    return failure("invalid_cursor", "cursor must be a value returned by list_messages.", 400);
  }
  const padded = raw.replace(/-/g, "+").replace(/_/g, "/");
  if (padded.length % 4 === 1) {
    return failure("invalid_cursor", "cursor is not a value this router issued.", 400);
  }
  let decoded: string;
  try {
    decoded = atob(padded + "=".repeat((4 - (padded.length % 4)) % 4));
  } catch {
    return failure("invalid_cursor", "cursor is not a value this router issued.", 400);
  }
  if (!/^[1-9][0-9]{0,15}$/.test(decoded)) {
    return failure("invalid_cursor", "cursor is not a value this router issued.", 400);
  }
  return { ok: true, seq: Number(decoded) };
}

export { isAgentId, isDeviceId };
