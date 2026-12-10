/**
 * The router's storage port and its SQLite implementation (Durable Object SQL).
 *
 * The tables are new in protocol v2 (`relay_*`). The v1 tables (`devices`,
 * `bots`, `messages`) of an existing deployment are left untouched: deleting
 * their data is a separate, explicit decision, not a side effect of deploying.
 *
 * Read state is one read position per recipient Agent: the highest `seq` it
 * acknowledged. A message is read when its `seq` is at or below its recipient's
 * position, so acknowledging a message also marks every earlier message of that
 * inbox read. There is no per-message read flag. The representation stays in
 * this file (`READ_POSITION`); the core and the operations only see `read`.
 */

import type { AgentDecl } from "../wire.js";
import type { ToolDefinition } from "./core/tools.js";
import type { AgentRef } from "./core/address.js";
import type { MessageKind, MessageRecord } from "./core/messaging.js";

export interface DeviceRow {
  device_id: string;
  name?: string;
  platform?: string;
  version?: string;
  connected_at: string;
  last_seen: string;
  agents_observed_at?: string;
  agents_refresh_error?: string;
}

export interface AgentRow {
  device_id: string;
  agent_id: string;
  name: string;
  description?: string;
  paused?: boolean;
}

/** A device's declared tools, as the router keeps them. */
export interface DeviceToolsRow {
  tools: ToolDefinition[];
  /** When the router stored this list (router clock). */
  updated_at: string;
  /** Entries the checks dropped from the declaration. */
  skipped: number;
}

export interface MessageQuery {
  agent: AgentRef;
  box: "inbox" | "sent";
  unreadOnly: boolean;
  threadId?: string;
  /** Only messages after this seq (the cursor). */
  afterSeq?: number;
  limit: number;
  /** Retention bound: only `created_at >= cutoff`. */
  cutoff: string;
}

export interface MessagePage {
  records: MessageRecord[];
  /** The seq to continue after, or null on the last page. */
  nextSeq: number | null;
}

export interface StorePort {
  getDevice(deviceId: string): DeviceRow | null;
  listDevices(): DeviceRow[];
  /** Insert or update; absent optional fields keep their stored value. */
  upsertDevice(row: Omit<DeviceRow, "agents_observed_at" | "agents_refresh_error">): void;
  touchDevice(deviceId: string, now: string): void;
  /** Remove a device, its Agents and its tools. Messages stay (they expire on their own). */
  deleteDevice(deviceId: string): void;

  listAgents(deviceId: string): AgentRow[];
  /** Replace the device's Agent list and clear its refresh error. */
  replaceAgents(deviceId: string, agents: readonly AgentDecl[], observedAt: string): void;
  setAgentsRefreshError(deviceId: string, error: string): void;

  /** The device's last declared tool list, or null if it never declared one. */
  getDeviceTools(deviceId: string): DeviceToolsRow | null;
  /** Replace the device's tool list (hello, tools_snapshot). */
  replaceDeviceTools(deviceId: string, tools: readonly ToolDefinition[], skipped: number, now: string): void;

  /** Store a message; `duplicate` when its idempotency key is already used. */
  insertMessage(record: MessageRecord): { inserted: true; record: MessageRecord } | { inserted: false };
  getMessage(messageId: string): MessageRecord | null;
  findByIdempotencyKey(from: AgentRef, key: string): MessageRecord | null;
  /** Free an idempotency key whose message is past retention (`created_at < cutoff`). */
  deleteExpiredByKey(from: AgentRef, key: string, cutoff: string): void;
  listMessages(query: MessageQuery): MessagePage;
  /** Agents of one device that have unread, retained messages. */
  agentsWithUnread(deviceId: string, cutoff: string): string[];
  /**
   * Move the recipient's read position up to this message (never down), which
   * marks it and every earlier message of that inbox read. Returns the message
   * as now stored.
   */
  acknowledge(record: MessageRecord): MessageRecord;
  /** Delete up to `limit` messages created before `cutoff`; returns how many. */
  deleteExpired(cutoff: string, limit: number): number;
}

export type SqlRow = Record<string, SqlStorageValue>;

/**
 * The read representation: one position per recipient Agent. `readExpr` is the
 * SQL boolean "this message (aliased m) is read".
 */
const READ_POSITION = {
  schema: [
    `CREATE TABLE IF NOT EXISTS relay_read_positions (
       device_id TEXT NOT NULL,
       agent_id TEXT NOT NULL,
       position INTEGER NOT NULL,
       PRIMARY KEY (device_id, agent_id)
     )`,
  ],
  readExpr: `(m.seq <= COALESCE((SELECT p.position FROM relay_read_positions p
     WHERE p.device_id = m.to_device AND p.agent_id = m.to_agent), 0))`,
  advance(sql: SqlStorage, record: MessageRecord): void {
    sql.exec(
      `INSERT INTO relay_read_positions (device_id, agent_id, position) VALUES (?, ?, ?)
       ON CONFLICT(device_id, agent_id) DO UPDATE SET position = MAX(position, excluded.position)`,
      record.to_device,
      record.to_agent,
      record.seq ?? 0,
    );
  },
} as const;

const READ_MODEL = READ_POSITION;

export const SCHEMA: readonly string[] = [
  `CREATE TABLE IF NOT EXISTS relay_devices (
     device_id TEXT PRIMARY KEY,
     name TEXT,
     platform TEXT,
     version TEXT,
     connected_at TEXT NOT NULL,
     last_seen TEXT NOT NULL,
     agents_observed_at TEXT,
     agents_refresh_error TEXT
   )`,
  `CREATE TABLE IF NOT EXISTS relay_device_tools (
     device_id TEXT PRIMARY KEY,
     tools TEXT NOT NULL,
     updated_at TEXT NOT NULL,
     skipped INTEGER NOT NULL DEFAULT 0
   )`,
  `CREATE TABLE IF NOT EXISTS relay_agents (
     device_id TEXT NOT NULL,
     agent_id TEXT NOT NULL,
     name TEXT NOT NULL,
     description TEXT,
     paused INTEGER NOT NULL DEFAULT 0,
     PRIMARY KEY (device_id, agent_id)
   )`,
  // seq is AUTOINCREMENT on purpose: rows are deleted after the retention
  // period, and a reused seq would make a client's cursor skip new messages.
  `CREATE TABLE IF NOT EXISTS relay_messages (
     seq INTEGER PRIMARY KEY AUTOINCREMENT,
     id TEXT NOT NULL UNIQUE,
     from_device TEXT NOT NULL,
     from_agent TEXT NOT NULL,
     to_device TEXT NOT NULL,
     to_agent TEXT NOT NULL,
     subject TEXT,
     body TEXT NOT NULL,
     kind TEXT NOT NULL,
     reply_to TEXT,
     thread_id TEXT NOT NULL,
     idempotency_key TEXT,
     created_at TEXT NOT NULL
   )`,
  `CREATE UNIQUE INDEX IF NOT EXISTS relay_messages_idem
     ON relay_messages(from_device, from_agent, idempotency_key)
     WHERE idempotency_key IS NOT NULL`,
  `CREATE INDEX IF NOT EXISTS relay_messages_inbox
     ON relay_messages(to_device, to_agent, seq)`,
  `CREATE INDEX IF NOT EXISTS relay_messages_sent
     ON relay_messages(from_device, from_agent, seq)`,
  `CREATE INDEX IF NOT EXISTS relay_messages_thread ON relay_messages(thread_id, seq)`,
  `CREATE INDEX IF NOT EXISTS relay_messages_created ON relay_messages(created_at)`,
  ...READ_MODEL.schema,
];

const MESSAGE_COLUMNS = `m.seq, m.id, m.from_device, m.from_agent, m.to_device, m.to_agent, m.subject,
  m.body, m.kind, m.reply_to, m.thread_id, m.idempotency_key, m.created_at,
  ${READ_MODEL.readExpr} AS is_read`;

function text(value: SqlStorageValue | undefined): string | undefined {
  return typeof value === "string" ? value : undefined;
}

function rowToMessage(row: SqlRow): MessageRecord {
  const subject = text(row.subject);
  const replyTo = text(row.reply_to);
  const key = text(row.idempotency_key);
  return {
    seq: Number(row.seq),
    id: String(row.id),
    from_device: String(row.from_device),
    from_agent: String(row.from_agent),
    to_device: String(row.to_device),
    to_agent: String(row.to_agent),
    ...(subject !== undefined ? { subject } : {}),
    body: String(row.body),
    kind: String(row.kind) as MessageKind,
    ...(replyTo !== undefined ? { reply_to: replyTo } : {}),
    thread_id: String(row.thread_id),
    ...(key !== undefined ? { idempotency_key: key } : {}),
    read: Number(row.is_read) === 1,
    created_at: String(row.created_at),
  };
}

function rowToDevice(row: SqlRow): DeviceRow {
  const optional = (name: keyof DeviceRow) => {
    const value = text(row[name]);
    return value !== undefined ? { [name]: value } : {};
  };
  return {
    device_id: String(row.device_id),
    ...optional("name"),
    ...optional("platform"),
    ...optional("version"),
    connected_at: String(row.connected_at),
    last_seen: String(row.last_seen),
    ...optional("agents_observed_at"),
    ...optional("agents_refresh_error"),
  };
}

export function createSqlStore(sql: SqlStorage): StorePort {
  const getMessage = (messageId: string): MessageRecord | null => {
    const row = sql
      .exec<SqlRow>(`SELECT ${MESSAGE_COLUMNS} FROM relay_messages m WHERE m.id = ?`, messageId)
      .toArray()[0];
    return row ? rowToMessage(row) : null;
  };

  return {
    getDevice(deviceId) {
      const row = sql.exec<SqlRow>(`SELECT * FROM relay_devices WHERE device_id = ?`, deviceId).toArray()[0];
      return row ? rowToDevice(row) : null;
    },

    listDevices() {
      return sql.exec<SqlRow>(`SELECT * FROM relay_devices ORDER BY device_id`).toArray().map(rowToDevice);
    },

    upsertDevice(row) {
      sql.exec(
        `INSERT INTO relay_devices (device_id, name, platform, version, connected_at, last_seen)
         VALUES (?, ?, ?, ?, ?, ?)
         ON CONFLICT(device_id) DO UPDATE SET
           name = COALESCE(excluded.name, relay_devices.name),
           platform = COALESCE(excluded.platform, relay_devices.platform),
           version = COALESCE(excluded.version, relay_devices.version),
           connected_at = excluded.connected_at,
           last_seen = excluded.last_seen`,
        row.device_id,
        row.name ?? null,
        row.platform ?? null,
        row.version ?? null,
        row.connected_at,
        row.last_seen,
      );
    },

    touchDevice(deviceId, now) {
      sql.exec(`UPDATE relay_devices SET last_seen = ? WHERE device_id = ?`, now, deviceId);
    },

    deleteDevice(deviceId) {
      sql.exec(`DELETE FROM relay_agents WHERE device_id = ?`, deviceId);
      sql.exec(`DELETE FROM relay_device_tools WHERE device_id = ?`, deviceId);
      sql.exec(`DELETE FROM relay_devices WHERE device_id = ?`, deviceId);
    },

    listAgents(deviceId) {
      return sql
        .exec<SqlRow>(`SELECT * FROM relay_agents WHERE device_id = ? ORDER BY rowid`, deviceId)
        .toArray()
        .map((row) => {
          const description = text(row.description);
          return {
            device_id: String(row.device_id),
            agent_id: String(row.agent_id),
            name: String(row.name),
            ...(description !== undefined ? { description } : {}),
            ...(Number(row.paused) === 1 ? { paused: true } : {}),
          };
        });
    },

    replaceAgents(deviceId, agents, observedAt) {
      sql.exec(`DELETE FROM relay_agents WHERE device_id = ?`, deviceId);
      for (const agent of agents) {
        sql.exec(
          `INSERT INTO relay_agents (device_id, agent_id, name, description, paused) VALUES (?, ?, ?, ?, ?)`,
          deviceId,
          agent.agent_id,
          agent.name,
          agent.description ?? null,
          agent.paused ? 1 : 0,
        );
      }
      sql.exec(
        `UPDATE relay_devices SET agents_observed_at = ?, agents_refresh_error = NULL WHERE device_id = ?`,
        observedAt,
        deviceId,
      );
    },

    setAgentsRefreshError(deviceId, error) {
      sql.exec(`UPDATE relay_devices SET agents_refresh_error = ? WHERE device_id = ?`, error, deviceId);
    },

    getDeviceTools(deviceId) {
      const row = sql
        .exec<SqlRow>(`SELECT tools, updated_at, skipped FROM relay_device_tools WHERE device_id = ?`, deviceId)
        .toArray()[0];
      if (!row) return null;
      let tools: ToolDefinition[] = [];
      try {
        const parsed: unknown = JSON.parse(String(row.tools));
        if (Array.isArray(parsed)) tools = parsed as ToolDefinition[];
      } catch {
        // a row this code wrote always parses; an unreadable one reads as no tools
      }
      return { tools, updated_at: String(row.updated_at), skipped: Number(row.skipped) };
    },

    replaceDeviceTools(deviceId, tools, skipped, now) {
      sql.exec(
        `INSERT INTO relay_device_tools (device_id, tools, updated_at, skipped) VALUES (?, ?, ?, ?)
         ON CONFLICT(device_id) DO UPDATE SET tools = excluded.tools, updated_at = excluded.updated_at,
           skipped = excluded.skipped`,
        deviceId,
        JSON.stringify(tools),
        now,
        skipped,
      );
    },

    insertMessage(record) {
      const cursor = sql.exec(
        `INSERT INTO relay_messages (id, from_device, from_agent, to_device, to_agent, subject, body,
           kind, reply_to, thread_id, idempotency_key, created_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT DO NOTHING`,
        record.id,
        record.from_device,
        record.from_agent,
        record.to_device,
        record.to_agent,
        record.subject ?? null,
        record.body,
        record.kind,
        record.reply_to ?? null,
        record.thread_id,
        record.idempotency_key ?? null,
        record.created_at,
      );
      if (cursor.rowsWritten === 0) return { inserted: false };
      const stored = getMessage(record.id);
      return stored ? { inserted: true, record: stored } : { inserted: false };
    },

    getMessage,

    findByIdempotencyKey(from, key) {
      const row = sql
        .exec<SqlRow>(
          `SELECT ${MESSAGE_COLUMNS} FROM relay_messages m
           WHERE m.from_device = ? AND m.from_agent = ? AND m.idempotency_key = ?`,
          from.device_id,
          from.agent_id,
          key,
        )
        .toArray()[0];
      return row ? rowToMessage(row) : null;
    },

    deleteExpiredByKey(from, key, cutoff) {
      sql.exec(
        `DELETE FROM relay_messages
         WHERE from_device = ? AND from_agent = ? AND idempotency_key = ? AND created_at < ?`,
        from.device_id,
        from.agent_id,
        key,
        cutoff,
      );
    },

    listMessages(query) {
      const own = query.box === "inbox" ? ["m.to_device = ?", "m.to_agent = ?"] : ["m.from_device = ?", "m.from_agent = ?"];
      const clauses = [...own, "m.created_at >= ?"];
      const params: SqlStorageValue[] = [query.agent.device_id, query.agent.agent_id, query.cutoff];
      if (query.unreadOnly) clauses.push(`NOT ${READ_MODEL.readExpr}`);
      if (query.threadId !== undefined) {
        clauses.push("m.thread_id = ?");
        params.push(query.threadId);
      }
      if (query.afterSeq !== undefined) {
        clauses.push("m.seq > ?");
        params.push(query.afterSeq);
      }
      const limit = Math.max(1, Math.trunc(query.limit));
      const rows = sql
        .exec<SqlRow>(
          `SELECT ${MESSAGE_COLUMNS} FROM relay_messages m
           WHERE ${clauses.join(" AND ")}
           ORDER BY m.seq LIMIT ?`,
          ...params,
          limit + 1,
        )
        .toArray();
      const records = rows.slice(0, limit).map(rowToMessage);
      const last = records[records.length - 1];
      return { records, nextSeq: rows.length > limit && last?.seq !== undefined ? last.seq : null };
    },

    agentsWithUnread(deviceId, cutoff) {
      return sql
        .exec<SqlRow>(
          `SELECT DISTINCT m.to_agent AS agent_id FROM relay_messages m
           WHERE m.to_device = ? AND m.created_at >= ? AND NOT ${READ_MODEL.readExpr}`,
          deviceId,
          cutoff,
        )
        .toArray()
        .map((row) => String(row.agent_id));
    },

    acknowledge(record) {
      READ_MODEL.advance(sql, record);
      return getMessage(record.id) ?? { ...record, read: true };
    },

    deleteExpired(cutoff, limit) {
      const cursor = sql.exec(
        `DELETE FROM relay_messages WHERE seq IN (
           SELECT seq FROM relay_messages WHERE created_at < ? ORDER BY created_at LIMIT ?)`,
        cutoff,
        Math.max(1, Math.trunc(limit)),
      );
      return cursor.rowsWritten;
    },
  };
}
