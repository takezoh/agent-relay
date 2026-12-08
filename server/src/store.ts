/**
 * SQLite storage for the MessageRouter Durable Object.
 *
 * Every query is bound, and every message query is scoped by device_id, so one
 * device can never read another's rows even if a tool argument is wrong.
 *
 * Duplicate detection uses `INSERT ... ON CONFLICT DO NOTHING RETURNING id`
 * and checks whether a row came back. `rowsWritten` is NOT usable for this
 * (see docs/design/verify-20261206-cloudflare-local.md §5.5).
 */

import type { BotRecord } from "./core/authorization.js";
import {
  encodeCursor,
  isReplyKind,
  type MessageCursor,
  type MessageDirection,
  type MessageRecord,
  type ReceivedMessage,
  type RequestMessage,
} from "./core/messages.js";
import { isMessageState } from "./core/state.js";
import { clampLimit } from "./limits.js";

export interface DeviceRecord {
  device_id: string;
  client_id: string;
  name?: string;
  platform?: string;
  connected_at: string;
  last_seen: string;
  /** When the daemon said it read `orca bot list --json` (RFC 3339, its clock). */
  bots_observed_at?: string;
  /** The last on-demand re-read failed; cleared by the next observation. */
  bots_refresh_error?: string;
}

export type SqlRow = Record<string, string | number | ArrayBuffer | null>;

export interface MessageListQuery {
  /** Omit for every device (a `RELAY_MCP_ADMINS` principal only). */
  deviceId?: string;
  direction: MessageDirection;
  /** Received messages only: skip the ones already acknowledged. */
  unreadOnly?: boolean;
  /** A request id (or one of its replies): the whole thread, request included. */
  conversationRoot?: string;
  /** Requests only: narrow to one bot. */
  botId?: string;
  /** Where the previous page ended. Pages are in insertion order (rowid). */
  cursor?: MessageCursor;
  limit?: number;
}

export interface MessagePage {
  records: MessageRecord[];
  /** The cursor of the last returned message, or null when the page is last. */
  nextCursor: string | null;
}

export interface RelayStore {
  insertMessage(record: MessageRecord): "inserted" | "duplicate";
  getMessage(deviceId: string, messageId: string): MessageRecord | null;
  /** One message by id, whichever device owns it (a `RELAY_MCP_ADMINS` read). */
  findMessage(messageId: string): MessageRecord | null;
  findByIdempotencyKey(deviceId: string, key: string): RequestMessage | null;
  updateMessage(record: RequestMessage): void;
  /**
   * Mark one received message read (or unread). Returns false when the message
   * is not in this device's rows. Idempotent: writing the same value again is
   * not an error (that is what makes `acknowledge` repeatable).
   */
  setMessageRead(deviceId: string, messageId: string, read: boolean, now: string): boolean;
  /** How many replies a request has (0 before the first answer). */
  countReplies(deviceId: string, requestId: string): number;
  listMessages(query: MessageListQuery): MessagePage;
  listQueued(deviceId: string, limit: number): RequestMessage[];
  /** `dispatching` rows whose last activity is at or before `updatedBeforeIso` (ACK loss). */
  listOverdueDispatching(updatedBeforeIso: string, limit: number): RequestMessage[];
  /** Non-terminal rows older than `createdBeforeIso`, for the expiry sweep. */
  listExpirable(createdBeforeIso: string, limit: number): RequestMessage[];
  getDevice(deviceId: string): DeviceRecord | null;
  listDevices(): DeviceRecord[];
  upsertDevice(record: DeviceRecord): void;
  touchDevice(deviceId: string, now: string): void;
  /** Delete a device row and its bot snapshot (the device's grace has passed). */
  deleteDevice(deviceId: string): void;
  /**
   * Replace one device's bot snapshot and stamp when it was observed. Only
   * called with a real observation: a failed `bot list` must not wipe the
   * previous one (protocol/README, hello.observed_at).
   */
  recordBotsSnapshot(deviceId: string, bots: BotRecord[], observedAt: string): void;
  /** Remember a failed on-demand re-read; the snapshot stays, marked stale. */
  setBotsRefreshError(deviceId: string, error: string): void;
  listBots(deviceId: string): BotRecord[];
  getBot(deviceId: string, botId: string): BotRecord | null;
}

export const SCHEMA: readonly string[] = [
  // One table, two directions. A request (`sent`) owns the delivery lifecycle;
  // a reply (`received`) owns `reply_to` / `kind` / `read`. Keeping them in one
  // table is what makes "the inbox" a query over messages instead of a field
  // on the request (the old `reply` column could hold exactly one answer).
  `CREATE TABLE IF NOT EXISTS messages (
     id TEXT PRIMARY KEY,
     device_id TEXT NOT NULL,
     direction TEXT NOT NULL,
     bot_id TEXT,
     bot_name TEXT,
     subject TEXT,
     body TEXT NOT NULL,
     reply_to TEXT,
     kind TEXT,
     idempotency_key TEXT,
     state TEXT,
     attempts INTEGER NOT NULL DEFAULT 0,
     orca_message_id TEXT,
     last_error TEXT,
     from_handle TEXT,
     read INTEGER NOT NULL DEFAULT 0,
     router_at TEXT,
     daemon_at TEXT,
     orca_at TEXT,
     created_at TEXT NOT NULL,
     updated_at TEXT NOT NULL
   )`,
  `CREATE UNIQUE INDEX IF NOT EXISTS messages_idem
     ON messages(device_id, idempotency_key)
     WHERE idempotency_key IS NOT NULL`,
  `CREATE INDEX IF NOT EXISTS messages_inbox
     ON messages(device_id, direction, read, created_at, id)`,
  `CREATE INDEX IF NOT EXISTS messages_thread
     ON messages(device_id, reply_to, created_at, id)`,
  `CREATE INDEX IF NOT EXISTS messages_state
     ON messages(device_id, state, created_at)`,
  `CREATE TABLE IF NOT EXISTS devices (
     device_id TEXT PRIMARY KEY,
     client_id TEXT NOT NULL DEFAULT '',
     name TEXT,
     platform TEXT,
     connected_at TEXT NOT NULL,
     last_seen TEXT NOT NULL,
     bots_observed_at TEXT,
     bots_refresh_error TEXT
   )`,
  `CREATE TABLE IF NOT EXISTS bots (
     device_id TEXT NOT NULL,
     bot_id TEXT NOT NULL,
     name TEXT NOT NULL,
     specialty TEXT,
     paused INTEGER NOT NULL DEFAULT 0,
     PRIMARY KEY (device_id, bot_id)
   )`,
];

export function createSqlStore(sql: SqlStorage): RelayStore {
  return {
    insertMessage(record) {
      const sent = record.direction === "sent" ? record : null;
      const received = record.direction === "received" ? record : null;
      const rows = sql
        .exec<SqlRow>(
          `INSERT INTO messages (id, device_id, direction, bot_id, bot_name, subject, body,
             reply_to, kind, idempotency_key, state, attempts, orca_message_id, last_error,
             from_handle, read, router_at, daemon_at, orca_at, created_at, updated_at)
           VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
           ON CONFLICT DO NOTHING
           RETURNING id`,
          record.id,
          record.device_id,
          record.direction,
          sent?.bot_id ?? null,
          sent?.bot_name ?? null,
          sent?.subject ?? null,
          record.body,
          record.reply_to ?? null,
          received?.kind ?? null,
          sent?.idempotency_key ?? null,
          sent?.state ?? null,
          sent?.attempts ?? 0,
          record.orca_message_id ?? null,
          sent?.last_error ?? null,
          received?.from_handle ?? null,
          // A request is never an unread inbox item; only a reply starts unread.
          received ? (received.read ? 1 : 0) : 1,
          sent?.acks.router_at ?? null,
          sent?.acks.daemon_at ?? null,
          sent?.acks.orca_at ?? null,
          record.created_at,
          record.updated_at,
        )
        .toArray();
      return rows.length > 0 ? "inserted" : "duplicate";
    },

    getMessage(deviceId, messageId) {
      const row = sql
        .exec<SqlRow>(
          `SELECT * FROM messages WHERE id = ? AND device_id = ?`,
          messageId,
          deviceId,
        )
        .toArray()[0];
      return row ? rowToRecord(row) : null;
    },

    findMessage(messageId) {
      const row = sql
        .exec<SqlRow>(`SELECT * FROM messages WHERE id = ?`, messageId)
        .toArray()[0];
      return row ? rowToRecord(row) : null;
    },

    findByIdempotencyKey(deviceId, key) {
      const row = sql
        .exec<SqlRow>(
          `SELECT * FROM messages
           WHERE device_id = ? AND idempotency_key = ? AND direction = 'sent'`,
          deviceId,
          key,
        )
        .toArray()[0];
      if (!row) return null;
      const record = rowToRecord(row);
      return record.direction === "sent" ? record : null;
    },

    updateMessage(record) {
      sql.exec(
        `UPDATE messages SET state = ?, attempts = ?, orca_message_id = ?, last_error = ?,
           daemon_at = ?, orca_at = ?, updated_at = ?
         WHERE id = ? AND device_id = ? AND direction = 'sent'`,
        record.state,
        record.attempts,
        record.orca_message_id ?? null,
        record.last_error ?? null,
        record.acks.daemon_at ?? null,
        record.acks.orca_at ?? null,
        record.updated_at,
        record.id,
        record.device_id,
      );
    },

    setMessageRead(deviceId, messageId, read, now) {
      const rows = sql
        .exec<SqlRow>(
          `UPDATE messages SET read = ?, updated_at = ?
           WHERE id = ? AND device_id = ? AND direction = 'received'
           RETURNING id`,
          read ? 1 : 0,
          now,
          messageId,
          deviceId,
        )
        .toArray();
      return rows.length > 0;
    },

    countReplies(deviceId, requestId) {
      const row = sql
        .exec<SqlRow>(
          `SELECT COUNT(*) AS n FROM messages
           WHERE device_id = ? AND direction = 'received' AND reply_to = ?`,
          deviceId,
          requestId,
        )
        .toArray()[0];
      return typeof row?.n === "number" ? row.n : 0;
    },

    listMessages(query) {
      const clauses = ["direction = ?"];
      const bindings: (string | number)[] = [query.direction];
      if (query.deviceId !== undefined) {
        clauses.push("device_id = ?");
        bindings.push(query.deviceId);
      }
      if (query.unreadOnly) {
        clauses.push("read = 0");
      }
      if (query.conversationRoot) {
        clauses.push("(id = ? OR reply_to = ?)");
        bindings.push(query.conversationRoot, query.conversationRoot);
      }
      if (query.botId) {
        clauses.push("bot_id = ?");
        bindings.push(query.botId);
      }
      if (query.cursor) {
        // rowid is the insertion order and unique, so a page boundary can
        // neither skip nor repeat a message (created_at ties are common: a
        // request and its answer can share a millisecond).
        clauses.push("rowid > ?");
        bindings.push(query.cursor.seq);
      }
      const limit = clampLimit(query.limit);
      // One extra row tells us whether another page exists.
      const rows = sql
        .exec<SqlRow>(
          `SELECT rowid AS seq, * FROM messages WHERE ${clauses.join(" AND ")}
           ORDER BY rowid LIMIT ?`,
          ...bindings,
          limit + 1,
        )
        .toArray();
      const hasMore = rows.length > limit;
      const page = hasMore ? rows.slice(0, limit) : rows;
      const last = page[page.length - 1];
      return {
        records: page.map(rowToRecord),
        nextCursor: hasMore && last ? encodeCursor({ seq: Number(last.seq) }) : null,
      };
    },

    listQueued(deviceId, limit) {
      return sql
        .exec<SqlRow>(
          `SELECT * FROM messages WHERE device_id = ? AND state = 'queued'
           ORDER BY created_at, id LIMIT ?`,
          deviceId,
          Math.max(1, Math.trunc(limit)),
        )
        .toArray()
        .map(rowToRequest);
    },

    listExpirable(createdBeforeIso, limit) {
      return sql
        .exec<SqlRow>(
          `SELECT * FROM messages
           WHERE state IN ('queued','dispatching','delivered') AND created_at <= ?
           ORDER BY created_at LIMIT ?`,
          createdBeforeIso,
          Math.max(1, Math.trunc(limit)),
        )
        .toArray()
        .map(rowToRequest);
    },

    listOverdueDispatching(updatedBeforeIso, limit) {
      return sql
        .exec<SqlRow>(
          `SELECT * FROM messages
           WHERE state = 'dispatching' AND updated_at <= ?
           ORDER BY updated_at, id LIMIT ?`,
          updatedBeforeIso,
          Math.max(1, Math.trunc(limit)),
        )
        .toArray()
        .map(rowToRequest);
    },

    getDevice(deviceId) {
      const row = sql
        .exec<SqlRow>(
          `SELECT device_id, client_id, name, platform, connected_at, last_seen,
             bots_observed_at, bots_refresh_error
           FROM devices WHERE device_id = ?`,
          deviceId,
        )
        .toArray()[0];
      return row ? rowToDevice(row) : null;
    },

    listDevices() {
      return sql
        .exec<SqlRow>(
          `SELECT device_id, client_id, name, platform, connected_at, last_seen,
             bots_observed_at, bots_refresh_error
           FROM devices ORDER BY device_id`,
        )
        .toArray()
        .map(rowToDevice);
    },

    upsertDevice(record) {
      sql.exec(
        `INSERT INTO devices (device_id, client_id, name, platform, connected_at, last_seen)
         VALUES (?, ?, ?, ?, ?, ?)
         ON CONFLICT(device_id) DO UPDATE SET
           last_seen = excluded.last_seen,
           client_id = CASE WHEN excluded.client_id = '' THEN devices.client_id
                            ELSE excluded.client_id END,
           name = COALESCE(excluded.name, devices.name),
           platform = COALESCE(excluded.platform, devices.platform)`,
        record.device_id,
        record.client_id,
        record.name ?? null,
        record.platform ?? null,
        record.connected_at,
        record.last_seen,
      );
    },

    touchDevice(deviceId, now) {
      sql.exec(`UPDATE devices SET last_seen = ? WHERE device_id = ?`, now, deviceId);
    },

    deleteDevice(deviceId) {
      sql.exec(`DELETE FROM bots WHERE device_id = ?`, deviceId);
      sql.exec(`DELETE FROM devices WHERE device_id = ?`, deviceId);
    },

    recordBotsSnapshot(deviceId, bots, observedAt) {
      sql.exec(`DELETE FROM bots WHERE device_id = ?`, deviceId);
      for (const bot of bots) {
        sql.exec(
          `INSERT INTO bots (device_id, bot_id, name, specialty, paused)
           VALUES (?, ?, ?, ?, ?)
           ON CONFLICT(device_id, bot_id) DO UPDATE SET
             name = excluded.name, specialty = excluded.specialty,
             paused = excluded.paused`,
          deviceId,
          bot.bot_id,
          bot.name,
          bot.specialty ?? null,
          bot.paused ? 1 : 0,
        );
      }
      sql.exec(
        `UPDATE devices SET bots_observed_at = ?, bots_refresh_error = NULL
         WHERE device_id = ?`,
        observedAt,
        deviceId,
      );
    },

    setBotsRefreshError(deviceId, error) {
      sql.exec(`UPDATE devices SET bots_refresh_error = ? WHERE device_id = ?`, error, deviceId);
    },

    listBots(deviceId) {
      return sql
        .exec<SqlRow>(
          `SELECT device_id, bot_id, name, specialty, paused
           FROM bots WHERE device_id = ? ORDER BY name, bot_id`,
          deviceId,
        )
        .toArray()
        .map(rowToBot);
    },

    getBot(deviceId, botId) {
      const row = sql
        .exec<SqlRow>(
          `SELECT device_id, bot_id, name, specialty, paused
           FROM bots WHERE device_id = ? AND bot_id = ?`,
          deviceId,
          botId,
        )
        .toArray()[0];
      return row ? rowToBot(row) : null;
    },
  };
}

function text(row: SqlRow, key: string): string | undefined {
  const value = row[key];
  return typeof value === "string" ? value : undefined;
}

function rowToRecord(row: SqlRow): MessageRecord {
  return text(row, "direction") === "received" ? rowToReceived(row) : rowToRequest(row);
}

function rowToRequest(row: SqlRow): RequestMessage {
  const direction = text(row, "direction");
  if (direction !== "sent") {
    throw new TypeError(`stored request has the wrong direction: ${String(direction)}`);
  }
  const state = text(row, "state");
  if (!isMessageState(state)) {
    throw new TypeError(`stored message has an unknown state: ${String(state)}`);
  }
  const read = Number(row.read) !== 0;
  return {
    id: text(row, "id") ?? "",
    device_id: text(row, "device_id") ?? "",
    direction: "sent",
    bot_id: text(row, "bot_id") ?? "",
    ...(text(row, "bot_name") ? { bot_name: text(row, "bot_name") } : {}),
    ...(text(row, "subject") ? { subject: text(row, "subject") } : {}),
    body: text(row, "body") ?? "",
    ...(text(row, "reply_to") ? { reply_to: text(row, "reply_to") } : {}),
    ...(text(row, "idempotency_key") ? { idempotency_key: text(row, "idempotency_key") } : {}),
    state,
    attempts: typeof row.attempts === "number" ? row.attempts : 0,
    ...(text(row, "orca_message_id") ? { orca_message_id: text(row, "orca_message_id") } : {}),
    ...(text(row, "last_error") ? { last_error: text(row, "last_error") } : {}),
    acks: {
      router_at: text(row, "router_at") ?? "",
      ...(text(row, "daemon_at") ? { daemon_at: text(row, "daemon_at") } : {}),
      ...(text(row, "orca_at") ? { orca_at: text(row, "orca_at") } : {}),
    },
    // Requests are not inbox items, so they are always "read" (no unread state).
    read,
    created_at: text(row, "created_at") ?? "",
    updated_at: text(row, "updated_at") ?? "",
  };
}

function rowToReceived(row: SqlRow): ReceivedMessage {
  const kind = text(row, "kind") ?? "reply";
  if (!isReplyKind(kind)) {
    throw new TypeError(`stored reply has an unknown kind: ${kind}`);
  }
  return {
    id: text(row, "id") ?? "",
    device_id: text(row, "device_id") ?? "",
    direction: "received",
    reply_to: text(row, "reply_to") ?? "",
    kind,
    body: text(row, "body") ?? "",
    read: Number(row.read) !== 0,
    ...(text(row, "orca_message_id") ? { orca_message_id: text(row, "orca_message_id") } : {}),
    ...(text(row, "from_handle") ? { from_handle: text(row, "from_handle") } : {}),
    created_at: text(row, "created_at") ?? "",
    updated_at: text(row, "updated_at") ?? "",
  };
}

function rowToDevice(row: SqlRow): DeviceRecord {
  return {
    device_id: text(row, "device_id") ?? "",
    client_id: text(row, "client_id") ?? "",
    ...(text(row, "name") ? { name: text(row, "name") } : {}),
    ...(text(row, "platform") ? { platform: text(row, "platform") } : {}),
    connected_at: text(row, "connected_at") ?? "",
    last_seen: text(row, "last_seen") ?? "",
    ...(text(row, "bots_observed_at") ? { bots_observed_at: text(row, "bots_observed_at") } : {}),
    ...(text(row, "bots_refresh_error") ? { bots_refresh_error: text(row, "bots_refresh_error") } : {}),
  };
}

function rowToBot(row: SqlRow): BotRecord {
  return {
    device_id: text(row, "device_id") ?? "",
    bot_id: text(row, "bot_id") ?? "",
    name: text(row, "name") ?? "",
    ...(text(row, "specialty") ? { specialty: text(row, "specialty") } : {}),
    paused: Number(row.paused) === 1,
  };
}
