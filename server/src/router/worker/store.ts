/**
 * The SQL implementation of StorePort (the relay_* tables).
 */

import type { AgentDecl } from "../../contract/frames.js";
import type { ToolDefinition } from "../../contract/tools.js";
import type { Sender } from "../../contract/agent.js";
import type { MessageRecord } from "../domain/messaging.js";
import type {
  AgentRow,
  DeviceRow,
  DeviceTarget,
  DeviceToolsRow,
  MessagePage,
  MessageQuery,
  StorePort,
} from "../ports/store.js";

export type SqlRow = Record<string, SqlStorageValue>;

/**
 * Cumulative positions and individual receipts. `readExpr` is the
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
    `CREATE TABLE IF NOT EXISTS relay_message_reads (seq INTEGER PRIMARY KEY REFERENCES relay_messages(seq) ON DELETE CASCADE)`,
    `CREATE TABLE IF NOT EXISTS relay_message_notified (seq INTEGER PRIMARY KEY REFERENCES relay_messages(seq) ON DELETE CASCADE)`,
  ],
  readExpr: `(m.seq <= COALESCE((SELECT p.position FROM relay_read_positions p
     WHERE p.device_id = m.to_device AND p.agent_id = m.to_agent), 0) OR EXISTS (SELECT 1 FROM relay_message_reads r WHERE r.seq=m.seq))`,
  // Per message, not a position: a device may notify out of order (a failed
  // send stops one message while later ones go), so there is nothing to move.
  notifiedExpr: `EXISTS (SELECT 1 FROM relay_message_notified n WHERE n.seq=m.seq)`,
  advance(sql: SqlStorage, record: MessageRecord): void {
    sql.exec(
      `INSERT INTO relay_read_positions (device_id, agent_id, position) VALUES (?, ?, ?)
       ON CONFLICT(device_id, agent_id) DO UPDATE SET position = MAX(position, excluded.position)`,
      record.to.device_id,
      record.to.agent_id,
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
  `CREATE TABLE IF NOT EXISTS relay_device_targets (
     device_id TEXT PRIMARY KEY,
     url TEXT NOT NULL,
     secret TEXT,
     updated_at TEXT NOT NULL
   )`,
  `CREATE TABLE IF NOT EXISTS relay_device_objects (
     device_id TEXT PRIMARY KEY,
     name TEXT NOT NULL,
     updated_at TEXT NOT NULL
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
  // `from_kind` is the sender discriminator; `from_agent` is null only for the
  // device itself, and the CHECK keeps the two from disagreeing.
  `CREATE TABLE IF NOT EXISTS relay_messages (
     seq INTEGER PRIMARY KEY AUTOINCREMENT,
     id TEXT NOT NULL UNIQUE,
     from_kind TEXT NOT NULL,
     from_device TEXT NOT NULL,
     from_agent TEXT,
     to_device TEXT NOT NULL,
     to_agent TEXT NOT NULL,
     subject TEXT,
     body TEXT NOT NULL,
     reply_to TEXT,
     thread_id TEXT NOT NULL,
     idempotency_key TEXT,
     created_at TEXT NOT NULL,
     CHECK ((from_kind = 'agent') = (from_agent IS NOT NULL))
   )`,
  `CREATE UNIQUE INDEX IF NOT EXISTS relay_messages_idem
     ON relay_messages(from_device, COALESCE(from_agent,''), idempotency_key)
     WHERE idempotency_key IS NOT NULL`,
  `CREATE INDEX IF NOT EXISTS relay_messages_inbox
     ON relay_messages(to_device, to_agent, seq)`,
  `CREATE INDEX IF NOT EXISTS relay_messages_sent
     ON relay_messages(from_device, from_agent, seq)`,
  `CREATE INDEX IF NOT EXISTS relay_messages_thread ON relay_messages(thread_id, seq)`,
  `CREATE INDEX IF NOT EXISTS relay_messages_created ON relay_messages(created_at)`,
  ...READ_MODEL.schema,
];

const MESSAGE_COLUMNS = `m.seq, m.id, m.from_kind, m.from_device, m.from_agent, m.to_device, m.to_agent, m.subject,
  m.body, m.reply_to, m.thread_id, m.idempotency_key, m.created_at,
  ${READ_MODEL.readExpr} AS is_read, ${READ_MODEL.notifiedExpr} AS is_notified`;

/** The key that stands for a sender in a unique index (see relay_messages_idem). */
function idempotencyAgent(sender: Sender): string {
  return sender.kind === "agent" ? sender.agent_id : "";
}

function text(value: SqlStorageValue | undefined): string | undefined {
  return typeof value === "string" ? value : undefined;
}

function rowToMessage(row: SqlRow): MessageRecord {
  const subject = text(row.subject);
  const replyTo = text(row.reply_to);
  const key = text(row.idempotency_key);
  const from: Sender =
    String(row.from_kind) === "agent"
      ? { kind: "agent", device_id: String(row.from_device), agent_id: String(row.from_agent) }
      : { kind: "device", device_id: String(row.from_device) };
  return {
    seq: Number(row.seq),
    id: String(row.id),
    from,
    to: { device_id: String(row.to_device), agent_id: String(row.to_agent) },
    ...(subject !== undefined ? { subject } : {}),
    body: String(row.body),
    ...(replyTo !== undefined ? { reply_to: replyTo } : {}),
    thread_id: String(row.thread_id),
    ...(key !== undefined ? { idempotency_key: key } : {}),
    read: Number(row.is_read) === 1,
    notified: Number(row.is_notified) === 1,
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
      sql.exec(`DELETE FROM relay_device_targets WHERE device_id = ?`, deviceId);
      sql.exec(`DELETE FROM relay_device_objects WHERE device_id = ?`, deviceId);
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

    setDeviceTarget(deviceId, target, now) {
      sql.exec(
        `INSERT INTO relay_device_targets (device_id, url, secret, updated_at) VALUES (?, ?, ?, ?)
         ON CONFLICT(device_id) DO UPDATE SET url = excluded.url, secret = excluded.secret,
           updated_at = excluded.updated_at`,
        deviceId,
        target.url,
        target.secret,
        now,
      );
    },

    clearDeviceTarget(deviceId) {
      sql.exec(`DELETE FROM relay_device_targets WHERE device_id = ?`, deviceId);
    },

    deviceTarget(deviceId): DeviceTarget | undefined {
      const row = sql
        .exec<SqlRow>(`SELECT url, secret FROM relay_device_targets WHERE device_id = ?`, deviceId)
        .toArray()[0];
      // A row without a secret was written by a version before secrets (after a
      // rollback): it is no target until the device declares again.
      if (row === undefined || row.secret === null) return undefined;
      return { url: String(row.url), secret: String(row.secret) };
    },

    setDeviceObject(deviceId, name, now) {
      sql.exec(
        `INSERT INTO relay_device_objects (device_id, name, updated_at) VALUES (?, ?, ?)
         ON CONFLICT(device_id) DO UPDATE SET name = excluded.name, updated_at = excluded.updated_at`,
        deviceId,
        name,
        now,
      );
    },

    deviceObject(deviceId) {
      const row = sql
        .exec<SqlRow>(`SELECT name FROM relay_device_objects WHERE device_id = ?`, deviceId)
        .toArray()[0];
      return row ? String(row.name) : undefined;
    },

    insertMessage(record) {
      const cursor = sql.exec(
        `INSERT INTO relay_messages (id, from_kind, from_device, from_agent, to_device, to_agent, subject, body,
           reply_to, thread_id, idempotency_key, created_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT DO NOTHING`,
        record.id,
        record.from.kind,
        record.from.device_id,
        record.from.kind === "agent" ? record.from.agent_id : null,
        record.to.device_id,
        record.to.agent_id,
        record.subject ?? null,
        record.body,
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
           WHERE m.from_device = ? AND COALESCE(m.from_agent,'') = ? AND m.idempotency_key = ?`,
          from.device_id,
          idempotencyAgent(from),
          key,
        )
        .toArray()[0];
      return row ? rowToMessage(row) : null;
    },

    deleteExpiredByKey(from, key, cutoff) {
      sql.exec(
        `DELETE FROM relay_messages
         WHERE from_device = ? AND COALESCE(from_agent,'') = ? AND idempotency_key = ? AND created_at < ?`,
        from.device_id,
        idempotencyAgent(from),
        key,
        cutoff,
      );
    },

    listMessages(query) {
      const own = query.box === "inbox"
        ? ["m.to_device = ?", "m.to_agent = ?"]
        : ["m.from_device = ?", "COALESCE(m.from_agent,'') = ?"];
      const clauses = [...own, "m.created_at >= ?"];
      const params: SqlStorageValue[] = [query.caller.device_id, idempotencyAgent(query.caller), query.cutoff];
      if (query.unreadOnly) clauses.push(`NOT ${READ_MODEL.readExpr}`);
      if (query.unnotifiedOnly) clauses.push(`NOT ${READ_MODEL.notifiedExpr}`);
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

    agentsWithUnnotified(deviceId, cutoff) {
      return sql
        .exec<SqlRow>(
          `SELECT DISTINCT m.to_agent AS agent_id FROM relay_messages m
           WHERE m.to_device = ? AND m.created_at >= ? AND NOT ${READ_MODEL.notifiedExpr}`,
          deviceId,
          cutoff,
        )
        .toArray()
        .map((row) => String(row.agent_id));
    },

    markNotified(record) {
      // One receipt per message, like mark_read. A device that notified a message
      // and failed on an earlier one leaves the window out of order, so there is
      // no position to advance.
      if (record.seq !== undefined) sql.exec("INSERT OR IGNORE INTO relay_message_notified (seq) VALUES (?)", record.seq);
      return getMessage(record.id) ?? { ...record, notified: true };
    },

    acknowledge(record) {
      READ_MODEL.advance(sql, record);
      return getMessage(record.id) ?? { ...record, read: true };
    },

    markRead(record) {
      // An individual receipt, not the cumulative position: earlier messages stay
      // unread.
      if (record.seq !== undefined) sql.exec("INSERT OR IGNORE INTO relay_message_reads (seq) VALUES (?)", record.seq);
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

// ----------------------------------------------------------- v1 store reset

/** The tables whose shape this contract changed; see resetLegacyStore. */
const RESET_TABLES = [
  "relay_message_reads",
  "relay_read_positions",
  "relay_messages",
  "transfer_chunks",
  "transfers",
] as const;

function columnsOf(sql: SqlStorage, table: string): string[] {
  return sql
    .exec<{ name: string }>(`PRAGMA table_info(${table})`)
    .toArray()
    .map((row) => String(row.name));
}

/**
 * Protocol v1 changed the shape of a message (tagged sender, no `kind`, no
 * `read` flag) and of a transfer (tagged owner). A store written by the older
 * contract is dropped instead of migrated: the relay keeps no log, and an old
 * read position would silently mark new messages read once AUTOINCREMENT starts
 * again at 1. Devices, Agent declarations and device tools are kept; a
 * connected device re-sends them in its next hello.
 *
 * The check is the shape itself, so this runs once and is a no-op afterwards.
 */
export function resetLegacyStore(sql: SqlStorage): void {
  // A target declared before targets carried a secret cannot be called so the
  // device knows it is the router: drop them; each device declares again on
  // its next PUT /device/tools.
  const targets = columnsOf(sql, "relay_device_targets");
  if (targets.length > 0 && !targets.includes("secret")) sql.exec(`DROP TABLE relay_device_targets`);
  const messages = columnsOf(sql, "relay_messages");
  const transfers = columnsOf(sql, "transfers");
  const legacy =
    messages.includes("kind") ||
    (messages.length > 0 && !messages.includes("from_kind")) ||
    (transfers.length > 0 && !transfers.includes("owner_kind"));
  if (!legacy) return;
  for (const table of RESET_TABLES) sql.exec(`DROP TABLE IF EXISTS ${table}`);
}
