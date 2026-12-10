/**
 * Messages: the record, send validation, retention, idempotency and cursors.
 * Pure: ids and timestamps are passed in.
 *
 * Delivery is one thing: a message is stored in the recipient Agent's inbox,
 * and that is when it is delivered. The only state after that is whether the
 * recipient acknowledged it (`read`). There is no queue, no attempt count and
 * no expiry state: a message is either retained (younger than the retention
 * period) or gone.
 *
 * How "read" is recorded is deliberately not part of the record: the store
 * computes `read` and implements `acknowledge` (router/store.ts, `ReadModel`).
 * Today it is one read time per message; a per-Agent read position would change
 * the store only, not this module or the tools.
 */

import { isAgentId, isDeviceId, parseAgentRef, type AgentRef } from "./address.js";

export const MESSAGE_KINDS = ["message", "reply", "progress", "error"] as const;
export type MessageKind = (typeof MESSAGE_KINDS)[number];

export function isMessageKind(value: unknown): value is MessageKind {
  return typeof value === "string" && (MESSAGE_KINDS as readonly string[]).includes(value);
}

/** Messages are deleted this long after they were created (7 days). */
export const DEFAULT_RETENTION_SECONDS = 7 * 24 * 60 * 60;

export const MAX_BODY_BYTES = 64 * 1024;
export const MAX_SUBJECT_LENGTH = 200;
export const MAX_IDEMPOTENCY_KEY_LENGTH = 200;

export interface MessageRecord {
  /** Insertion position (AUTOINCREMENT); absent until stored. */
  seq?: number;
  id: string;
  from_device: string;
  from_agent: string;
  to_device: string;
  to_agent: string;
  subject?: string;
  body: string;
  kind: MessageKind;
  /** The message this one answers, if any. A reference, not a permission. */
  reply_to?: string;
  /** The first message of the conversation (its own id when it starts one). */
  thread_id: string;
  idempotency_key?: string;
  /** Has the recipient acknowledged it? Computed by the store's read model. */
  read: boolean;
  created_at: string;
}

export interface SendInput {
  to: AgentRef;
  body: string;
  subject?: string;
  kind: MessageKind;
  reply_to?: string;
  idempotency_key?: string;
}

export interface Failure {
  ok: false;
  code: string;
  message: string;
  status: number;
}

export function failure(code: string, message: string, status: number): Failure {
  return { ok: false, code, message, status };
}

const MESSAGE_ID_PATTERN = /^msg_[0-9a-f]{12,}$/i;

/** Message ids the relay mints: `msg_` + at least 12 hex characters. */
export function isMessageId(value: unknown): value is string {
  return typeof value === "string" && MESSAGE_ID_PATTERN.test(value);
}

export function utf8Length(text: string): number {
  return new TextEncoder().encode(text).length;
}

/**
 * Validate `send_message` arguments. The sender is not an argument: it is the
 * calling Agent, which the router knows from the connection.
 *
 * `kind` defaults to `reply` when `reply_to` is given and to `message`
 * otherwise.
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
  if (args.kind !== undefined && !isMessageKind(args.kind)) {
    return failure("invalid_kind", `kind must be one of ${MESSAGE_KINDS.join(", ")}.`, 400);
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
  const kind: MessageKind = isMessageKind(args.kind) ? args.kind : replyTo ? "reply" : "message";
  return {
    ok: true,
    value: {
      to,
      body: args.body,
      ...(typeof args.subject === "string" && args.subject !== "" ? { subject: args.subject } : {}),
      kind,
      ...(replyTo ? { reply_to: replyTo } : {}),
      ...(typeof args.idempotency_key === "string" ? { idempotency_key: args.idempotency_key } : {}),
    },
  };
}

export function createMessage(input: {
  id: string;
  from: AgentRef;
  send: SendInput;
  /** The thread of the message `reply_to` names, when it exists. */
  parentThreadId?: string;
  now: string;
}): MessageRecord {
  return {
    id: input.id,
    from_device: input.from.device_id,
    from_agent: input.from.agent_id,
    to_device: input.send.to.device_id,
    to_agent: input.send.to.agent_id,
    ...(input.send.subject ? { subject: input.send.subject } : {}),
    body: input.send.body,
    kind: input.send.kind,
    ...(input.send.reply_to ? { reply_to: input.send.reply_to } : {}),
    thread_id: input.parentThreadId ?? input.id,
    ...(input.send.idempotency_key ? { idempotency_key: input.send.idempotency_key } : {}),
    read: false,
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
  kind: MessageKind;
  reply_to?: string;
}): string {
  return JSON.stringify([
    value.to_device,
    value.to_agent,
    value.subject ?? "",
    value.body,
    value.kind,
    value.reply_to ?? "",
  ]);
}

/**
 * Same key, same content: replay the stored message. Same key, different
 * content: a conflict, never an overwrite. The caller has already discarded an
 * existing row that is no longer retained (a key whose message expired is free
 * again).
 */
export function decideIdempotency(
  existing: MessageRecord | null,
  incoming: SendInput,
): "create" | "replay" | "conflict" {
  if (!incoming.idempotency_key || !existing) return "create";
  const same =
    fingerprint(existing) ===
    fingerprint({
      to_device: incoming.to.device_id,
      to_agent: incoming.to.agent_id,
      ...(incoming.subject ? { subject: incoming.subject } : {}),
      body: incoming.body,
      kind: incoming.kind,
      ...(incoming.reply_to ? { reply_to: incoming.reply_to } : {}),
    });
  return same ? "replay" : "conflict";
}

// ------------------------------------------------------------------- views

/**
 * One message as the tools return it. `state` is derived: `delivered` once it
 * is in the inbox (always, for a stored message), `read` once acknowledged.
 */
export function publicMessage(record: MessageRecord): Record<string, unknown> {
  return {
    message_id: record.id,
    from: `${record.from_device}/${record.from_agent}`,
    to: `${record.to_device}/${record.to_agent}`,
    subject: record.subject ?? null,
    body: record.body,
    kind: record.kind,
    reply_to: record.reply_to ?? null,
    thread_id: record.thread_id,
    state: record.read ? "read" : "delivered",
    read: record.read,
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
