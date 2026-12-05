/**
 * `send_message` argument validation and the idempotency decision.
 *
 * Idempotency is keyed on (device, idempotency_key). A replay returns the
 * stored message; the same key with different content is a conflict, never a
 * silent overwrite. The device is *not* part of the arguments: it comes from
 * the verified credential (see core/auth.ts and core/authorization.ts).
 */

export const MAX_BODY_BYTES = 64 * 1024;
export const MAX_SUBJECT_LENGTH = 200;
export const MAX_IDEMPOTENCY_KEY_LENGTH = 200;
export const MAX_BOT_NAME_LENGTH = 120;

export interface SendMessageInput {
  bot_id: string;
  bot_name?: string;
  subject?: string;
  body: string;
  reply_to?: string;
  idempotency_key?: string;
}

export type ValidationFailure = {
  ok: false;
  code: string;
  message: string;
  status: number;
};

export type Validation =
  | { ok: true; value: SendMessageInput }
  | ValidationFailure;

export const UUID_PATTERN =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const MESSAGE_ID_PATTERN = /^msg_[0-9a-f]{12,}$/i;

export function isUuid(value: unknown): value is string {
  return typeof value === "string" && UUID_PATTERN.test(value);
}

/** Message ids the bridge mints: `msg_` + 12 hex chars. */
export function isMessageId(value: unknown): value is string {
  return typeof value === "string" && MESSAGE_ID_PATTERN.test(value);
}

export function utf8Length(text: string): number {
  return new TextEncoder().encode(text).length;
}

function invalid(code: string, message: string, status: number): ValidationFailure {
  return { ok: false, code, message, status };
}

export function validateSendMessage(args: Record<string, unknown>): Validation {
  if (!isUuid(args.bot_id)) {
    return invalid("invalid_bot_id", "bot_id must be the Orca bot UUID (bot list --json).", 400);
  }
  if (typeof args.body !== "string" || args.body.trim() === "") {
    return invalid("empty_body", "body is required.", 400);
  }
  if (utf8Length(args.body) > MAX_BODY_BYTES) {
    return invalid("body_too_large", `body must be at most ${MAX_BODY_BYTES} bytes.`, 413);
  }
  if (args.subject !== undefined && typeof args.subject !== "string") {
    return invalid("invalid_subject", "subject must be a string.", 400);
  }
  if (typeof args.subject === "string" && args.subject.length > MAX_SUBJECT_LENGTH) {
    return invalid(
      "invalid_subject",
      `subject must be at most ${MAX_SUBJECT_LENGTH} characters.`,
      400,
    );
  }
  if (args.reply_to !== undefined && !isMessageId(args.reply_to)) {
    return invalid("invalid_reply_to", "reply_to must be a message id (msg_...).", 400);
  }
  if (args.idempotency_key !== undefined) {
    if (typeof args.idempotency_key !== "string" || args.idempotency_key.trim() === "") {
      return invalid("invalid_idempotency_key", "idempotency_key must be a non-empty string.", 400);
    }
    if (args.idempotency_key.length > MAX_IDEMPOTENCY_KEY_LENGTH) {
      return invalid(
        "invalid_idempotency_key",
        `idempotency_key must be at most ${MAX_IDEMPOTENCY_KEY_LENGTH} characters.`,
        400,
      );
    }
  }
  if (args.bot_name !== undefined && typeof args.bot_name !== "string") {
    return invalid("invalid_bot_name", "bot_name must be a string.", 400);
  }
  if (typeof args.bot_name === "string" && args.bot_name.length > MAX_BOT_NAME_LENGTH) {
    return invalid(
      "invalid_bot_name",
      `bot_name must be at most ${MAX_BOT_NAME_LENGTH} characters.`,
      400,
    );
  }

  return {
    ok: true,
    value: {
      bot_id: args.bot_id,
      ...(typeof args.bot_name === "string" ? { bot_name: args.bot_name } : {}),
      ...(typeof args.subject === "string" ? { subject: args.subject } : {}),
      body: args.body,
      ...(typeof args.reply_to === "string" ? { reply_to: args.reply_to } : {}),
      ...(typeof args.idempotency_key === "string" && args.idempotency_key.trim() !== ""
        ? { idempotency_key: args.idempotency_key }
        : {}),
    },
  };
}

export type IdempotencyAction = "skip" | "create" | "replay" | "conflict";

/**
 * Content fingerprint that decides replay vs conflict. Only fields that change
 * what would be delivered are included.
 */
export function fingerprint(input: SendMessageInput): string {
  return JSON.stringify([input.bot_id, input.subject ?? "", input.body, input.reply_to ?? ""]);
}

export interface StoredFingerprint {
  device_id: string;
  bot_id: string;
  subject?: string;
  body: string;
  reply_to?: string;
}

export function decideIdempotency(
  existing: StoredFingerprint | null | undefined,
  incoming: SendMessageInput & { device_id: string },
): { action: IdempotencyAction; reason?: string } {
  if (!incoming.idempotency_key) return { action: "create" };
  if (!existing) return { action: "create" };
  if (existing.device_id !== incoming.device_id) return { action: "create" };
  if (fingerprint(existing) === fingerprint(incoming)) {
    return { action: "replay", reason: "same_key_same_content" };
  }
  return { action: "conflict", reason: "same_key_different_content" };
}
