/**
 * Wire protocol between the Local Daemon and the MessageRouter Durable Object.
 * This file is the parser boundary: frames arrive from the network, so every
 * field is checked here and nowhere else.
 */

import { isMessageId } from "./core/idempotency.js";

export interface DeviceInfo {
  name?: string;
  platform?: string;
}

export interface BotSnapshot {
  bot_id: string;
  name: string;
  specialty?: string;
  /** Informational: a paused bot is still started and delivered to (protocol/README). */
  paused?: boolean;
}

export type DaemonFrame =
  | {
      type: "hello";
      protocol?: number;
      /**
       * When `orca bot list --json` finished, on the daemon's clock. Absent
       * means the daemon claims no observation: the router keeps the snapshot
       * and observed_at it already has (protocol/README).
       */
      observed_at?: string;
      device?: DeviceInfo;
      bots: BotSnapshot[];
      /** Bots dropped because they did not parse. */
      skipped_bots: number;
    }
  | { type: "ack"; stage: "daemon"; message_id: string }
  | { type: "ack"; stage: "orca"; message_id: string; orca_message_id: string }
  | { type: "nack"; message_id: string; reason: string; code: string }
  | {
      type: "bots_snapshot";
      /** When the daemon finished `orca bot list --json` (its clock, RFC 3339). */
      observed_at: string;
      bots: BotSnapshot[];
      /** Bots dropped because they did not parse. */
      skipped_bots: number;
    }
  | { type: "bots_refresh_failed"; code: string; reason: string }
  | {
      type: "reply";
      request_id: string;
      orca_message_id: string;
      /** Which answer this is: one request may get several (protocol/README). */
      kind: ReplyKind;
      body: string;
      from_handle: string;
    }
  | { type: "ping" };

export type ParseResult =
  | { ok: true; frame: DaemonFrame }
  | { ok: false; code: string; message: string };

const MAX_REASON_LENGTH = 500;
const MAX_CODE_LENGTH = 100;
const MAX_REPLY_BODY_BYTES = 64 * 1024;
const MAX_BOTS = 500;

/** Answer labels a reply frame may carry (protocol/schema/reply.json, Local MCP `kind`). */
export const REPLY_KINDS = ["reply", "progress", "error"] as const;
export type ReplyKind = (typeof REPLY_KINDS)[number];

export function isReplyKind(value: unknown): value is ReplyKind {
  return typeof value === "string" && (REPLY_KINDS as readonly string[]).includes(value);
}

export function parseDaemonFrame(raw: unknown): ParseResult {
  if (typeof raw !== "string") {
    return fail("bad_frame", "Frames must be JSON text.");
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return fail("bad_frame", "Frames must be JSON text.");
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return fail("bad_frame", "Frames must be a JSON object.");
  }
  const frame = parsed as Record<string, unknown>;
  const type = frame.type;
  const messageId = typeof frame.message_id === "string" ? frame.message_id : "";

  switch (type) {
    case "hello": {
      const observedAt = frame.observed_at;
      if (observedAt !== undefined && !isIsoTime(observedAt)) {
        return fail("bad_frame", "hello.observed_at must be an RFC 3339 time.");
      }
      const { bots, skipped } = parseBots(frame.bots);
      const device = frame.device;
      const deviceInfo: DeviceInfo = {};
      if (device && typeof device === "object") {
        const record = device as Record<string, unknown>;
        if (typeof record.name === "string") deviceInfo.name = record.name;
        if (typeof record.platform === "string") deviceInfo.platform = record.platform;
      }
      return {
        ok: true,
        frame: {
          type: "hello",
          ...(typeof frame.protocol === "number" ? { protocol: frame.protocol } : {}),
          ...(typeof observedAt === "string" ? { observed_at: observedAt } : {}),
          device: deviceInfo,
          bots,
          skipped_bots: skipped,
        },
      };
    }

    case "ack": {
      if (!isMessageId(messageId)) {
        return fail("bad_frame", "ack needs a relay message_id (msg_...).");
      }
      if (frame.stage === "daemon") {
        return { ok: true, frame: { type: "ack", stage: "daemon", message_id: messageId } };
      }
      if (frame.stage === "orca") {
        const orcaMessageId =
          typeof frame.orca_message_id === "string" ? frame.orca_message_id : "";
        if (orcaMessageId === "") {
          return fail("bad_frame", "an orca ack needs the Orca messageId.");
        }
        return {
          ok: true,
          frame: {
            type: "ack",
            stage: "orca",
            message_id: messageId,
            orca_message_id: orcaMessageId,
          },
        };
      }
      return fail("bad_frame", "ack stage must be 'daemon' or 'orca'.");
    }

    case "nack": {
      if (!isMessageId(messageId)) {
        return fail("bad_frame", "nack needs a relay message_id (msg_...).");
      }
      // The code is what the router classifies the failure by (protocol/README,
      // C-6/C-7). Without it the only safe reading would be "unknown", so a
      // code-less nack is a broken frame rather than a retryable one.
      const code = typeof frame.code === "string" ? frame.code.trim().slice(0, MAX_CODE_LENGTH) : "";
      if (code === "") {
        return fail("bad_frame", "nack needs a code (protocol/schema/nack.json).");
      }
      const reason = typeof frame.reason === "string" ? frame.reason.slice(0, MAX_REASON_LENGTH) : "nack";
      return { ok: true, frame: { type: "nack", message_id: messageId, reason, code } };
    }

    case "reply": {
      if (!isMessageId(frame.request_id)) {
        return fail("bad_frame", "reply needs request_id (the relay msg_... it answers).");
      }
      // An absent kind means an answer (the Local MCP default). A kind neither
      // side knows is a broken frame: the router would store a label nobody
      // could interpret (C-12).
      const kind = frame.kind === undefined ? "reply" : frame.kind;
      if (!isReplyKind(kind)) {
        return fail("bad_frame", "reply.kind must be one of reply, progress, error.");
      }
      const body = typeof frame.body === "string" ? frame.body : "";
      if (new TextEncoder().encode(body).length > MAX_REPLY_BODY_BYTES) {
        return fail("bad_frame", "reply body is too large.");
      }
      return {
        ok: true,
        frame: {
          type: "reply",
          request_id: frame.request_id,
          orca_message_id: typeof frame.orca_message_id === "string" ? frame.orca_message_id : "",
          kind,
          body,
          from_handle: typeof frame.from_handle === "string" ? frame.from_handle : "",
        },
      };
    }

    case "bots_snapshot": {
      if (!isIsoTime(frame.observed_at)) {
        return fail("bad_frame", "bots_snapshot needs observed_at (an RFC 3339 time).");
      }
      const { bots, skipped } = parseBots(frame.bots);
      return {
        ok: true,
        frame: {
          type: "bots_snapshot",
          observed_at: frame.observed_at,
          bots,
          skipped_bots: skipped,
        },
      };
    }

    case "bots_refresh_failed": {
      // The code classifies the failure for the router and the caller; without
      // it the frame could only be recorded as an anonymous error.
      const code = typeof frame.code === "string" ? frame.code.trim().slice(0, MAX_CODE_LENGTH) : "";
      if (code === "") {
        return fail("bad_frame", "bots_refresh_failed needs a code.");
      }
      const reason =
        typeof frame.reason === "string" ? frame.reason.slice(0, MAX_REASON_LENGTH) : "bot list failed";
      return { ok: true, frame: { type: "bots_refresh_failed", code, reason } };
    }

    case "ping":
      return { ok: true, frame: { type: "ping" } };

    default:
      return fail("unknown_frame", `Unknown frame type: ${String(type)}.`);
  }
}

function fail(code: string, message: string): ParseResult {
  return { ok: false, code, message };
}

/** RFC 3339 as JavaScript parses it; the wire carries the daemon's clock. */
export function isIsoTime(value: unknown): value is string {
  return typeof value === "string" && value !== "" && !Number.isNaN(Date.parse(value));
}

/**
 * Parse a bot snapshot list. One bad row is skipped and counted, not fatal:
 * a single malformed `orca bot list` line must not drop the whole inventory.
 */
function parseBots(raw: unknown): { bots: BotSnapshot[]; skipped: number } {
  const bots: BotSnapshot[] = [];
  let skipped = 0;
  const candidates = Array.isArray(raw) ? raw.slice(0, MAX_BOTS) : [];
  for (const candidate of candidates) {
    if (!candidate || typeof candidate !== "object") {
      skipped += 1;
      continue;
    }
    const bot = candidate as Record<string, unknown>;
    if (typeof bot.bot_id !== "string" || typeof bot.name !== "string" || bot.name === "") {
      skipped += 1;
      continue;
    }
    bots.push({
      bot_id: bot.bot_id,
      name: bot.name,
      ...(typeof bot.specialty === "string" && bot.specialty !== ""
        ? { specialty: bot.specialty }
        : {}),
      ...(typeof bot.paused === "boolean" ? { paused: bot.paused } : {}),
    });
  }
  return { bots, skipped };
}

export interface DispatchFrameMessage {
  message_id: string;
  bot_id: string;
  bot_name: string | null;
  subject: string | null;
  body: string;
  reply_to: string | null;
  created_at: string;
}

/** The revision this implementation speaks; protocol/version is its source. */
export const PROTOCOL_VERSION = 1 as const;

export type RouterFrame =
  | { type: "welcome"; protocol: typeof PROTOCOL_VERSION; device_id: string; queued: number; bots: number }
  | {
      type: "dispatch";
      protocol: typeof PROTOCOL_VERSION;
      /** The message's deadline (created_at + TTL); a daemon must not start an attempt after it. */
      expires_at: string;
      message: DispatchFrameMessage;
      attempt: number;
    }
  | {
      type: "ack_recorded";
      stage: "daemon" | "orca";
      message_id: string;
      state: string;
    }
  | { type: "pong" }
  | { type: "error"; code: string; message: string }
  /** Asks the daemon for a fresh `orca bot list --json` (list_bots refresh). */
  | { type: "bots_refresh" };

/**
 * Build one dispatch frame. Pure and exported so the test can compare it with
 * protocol/fixtures/worker-dispatch.json: the fixture is the contract, this is
 * the only place that produces the frame.
 */
export function buildDispatchFrame(
  record: {
    id: string;
    bot_id: string;
    bot_name?: string;
    subject?: string;
    body: string;
    reply_to?: string;
    created_at: string;
  },
  attempt: number,
  ttlSeconds: number,
): RouterFrame {
  const created = Date.parse(record.created_at);
  const deadline = Number.isNaN(created)
    ? new Date(Date.now() + ttlSeconds * 1000)
    : new Date(created + ttlSeconds * 1000);
  return {
    type: "dispatch",
    protocol: PROTOCOL_VERSION,
    expires_at: deadline.toISOString(),
    message: {
      message_id: record.id,
      bot_id: record.bot_id,
      bot_name: record.bot_name ?? null,
      subject: record.subject ?? null,
      body: record.body,
      reply_to: record.reply_to ?? null,
      created_at: record.created_at,
    },
    attempt,
  };
}

export function encodeFrame(frame: RouterFrame): string {
  return JSON.stringify(frame);
}
