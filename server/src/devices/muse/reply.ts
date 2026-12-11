/**
 * The Muse unread reply is one exact line in the original thread. Pure: takes
 * the request record and the tool arguments, returns a decision.
 *
 * The host calls this before the router sees the call, so a Muse reply that
 * does not match the request it answers never leaves the Worker.
 */

export interface MuseRequest {
  readonly id: string;
  readonly number: string;
}

export interface ReplyDecision {
  readonly ok: boolean;
  readonly message?: string;
}

export function scopedReply(
  args: Record<string, unknown>,
  request: MuseRequest | undefined,
  keyId: string,
  sender: string | undefined,
): ReplyDecision {
  if (!request && keyId === "") return { ok: true };

  const replyId = typeof args.reply_to === "string" ? args.reply_to : "";
  const body = typeof args.body === "string" ? args.body : "";
  const matches =
    request !== undefined &&
    request.id === keyId &&
    request.id === replyId &&
    args.to === sender &&
    (args.kind ?? "reply") === "reply" &&
    args.attachments === undefined &&
    args.subject === undefined &&
    typeof args.body === "string" &&
    new RegExp("^" + request.number + ": (0|[1-9][0-9]*) unread$").test(body) &&
    !body.includes("\n") &&
    !body.includes("\r");

  return matches
    ? { ok: true }
    : { ok: false, message: "Expected one count reply in the original sender's thread." };
}

/** The idempotency key prefix that ties a reply to the request it answers. */
export const REPLY_KEY_PREFIX = "muse-reply-";

export function replyKeyId(key: unknown): string {
  return typeof key === "string" && key.startsWith(REPLY_KEY_PREFIX) ? key.slice(REPLY_KEY_PREFIX.length) : "";
}
