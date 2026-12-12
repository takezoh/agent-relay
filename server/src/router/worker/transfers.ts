import {
  chunkLength,
  signCapability,
  TransferError,
  validateBegin,
  verifyCapability,
  type Grant,
} from "../domain/transfers.js";
import { formatAgentRef, type Sender } from "../../contract/agent.js";

const DAY = 86400000;
type Transfer = {
  id: string;
  /** The owner: an Agent (`owner_agent` set) or the device itself (null). */
  owner_kind: "agent" | "device";
  owner_device: string;
  owner_agent: string | null;
  name: string;
  mime: string;
  size: number;
  chunk_size: number;
  chunk_count: number;
  sha256: string | null;
  state: string;
  message_id: string | null;
  deadline: number;
  expires: number;
  recipient: string | null;
};
type Chunk = { idx: number; object_key: string; sha256: string };
export const transferSchema = [
  `CREATE TABLE IF NOT EXISTS transfers (id TEXT PRIMARY KEY, owner_kind TEXT NOT NULL, owner_device TEXT NOT NULL, owner_agent TEXT,
     name TEXT, mime TEXT, size INTEGER, chunk_size INTEGER, chunk_count INTEGER, sha256 TEXT, state TEXT, message_id TEXT,
     deadline INTEGER, expires INTEGER, recipient TEXT,
     CHECK ((owner_kind = 'agent') = (owner_agent IS NOT NULL)))`,
  "CREATE INDEX IF NOT EXISTS transfers_message ON transfers(message_id)",
  "CREATE TABLE IF NOT EXISTS transfer_chunks (transfer_id TEXT, idx INTEGER, object_key TEXT, sha256 TEXT, PRIMARY KEY(transfer_id,idx))",
  "CREATE TABLE IF NOT EXISTS relay_keys (name TEXT PRIMARY KEY, key BLOB)",
];

export class Transfers {
  private readonly sql: SqlStorage;
  private key?: Promise<CryptoKey>;
  private readonly waiting = new Map<string, Set<() => void>>();
  constructor(
    private ctx: DurableObjectState,
    private env: Env,
  ) {
    this.sql = ctx.storage.sql;
  }

  transaction<T>(fn: () => T) {
    return this.ctx.storage.transactionSync(fn);
  }

  private signingKey() {
    if (!this.key) {
      this.sql.exec(
        "INSERT OR IGNORE INTO relay_keys VALUES ('cap',?)",
        crypto.getRandomValues(new Uint8Array(32)).buffer,
      );
      const raw = this.sql
        .exec<{ key: ArrayBuffer }>("SELECT key FROM relay_keys WHERE name='cap'")
        .one().key;
      this.key = crypto.subtle.importKey("raw", raw, { name: "HMAC", hash: "SHA-256" }, false, [
        "sign",
        "verify",
      ]);
    }
    return this.key;
  }

  private load(id: unknown) {
    const row =
      typeof id === "string" &&
      this.sql.exec<Transfer>("SELECT * FROM transfers WHERE id=?", id).toArray()[0];
    if (!row) throw new TransferError("transfer_not_found", 404);
    if (row.state !== "aborted" && row.state !== "deleted") {
      if (row.expires <= Date.now()) this.close(row, row.message_id ? "deleted" : "aborted");
      else if (row.state === "uploading" && row.deadline <= Date.now()) this.close(row, "aborted");
    }
    return row;
  }

  private close(t: Transfer, state: string) {
    this.sql.exec("UPDATE transfers SET state=? WHERE id=?", state, t.id);
    t.state = state;
    this.wake(t.id);
    this.ctx.waitUntil(this.ctx.storage.setAlarm(Date.now() + 1000));
  }

  async sweep() {
    const now = Date.now();
    const expired = this.sql.exec<{ id: string }>(
      "UPDATE transfers SET state=CASE WHEN message_id IS NOT NULL AND expires<=? THEN 'deleted' ELSE 'aborted' END WHERE state IN ('uploading','complete') AND (expires<=? OR (state='uploading' AND deadline<=?)) RETURNING id",
      now,
      now,
      now,
    );
    for (const row of expired) this.wake(row.id);
    const chunks = this.sql
      .exec<
        Chunk & { transfer_id: string }
      >("SELECT c.* FROM transfer_chunks c JOIN transfers t ON t.id=c.transfer_id WHERE t.state IN ('deleted','aborted') LIMIT 500")
      .toArray();
    if (chunks.length) {
      try {
        await this.env.RELAY_BLOBS.delete(chunks.map((c) => c.object_key));
      } catch {
        // Keep the manifest until deletion succeeds, including across restarts.
        await this.ctx.storage.setAlarm(Date.now() + 60000);
        return;
      }
      for (const c of chunks)
        this.sql.exec(
          "DELETE FROM transfer_chunks WHERE transfer_id=? AND idx=? AND object_key=?",
          c.transfer_id,
          c.idx,
          c.object_key,
        );
    }
    this.sql.exec(
      "DELETE FROM transfers WHERE expires<=? AND NOT EXISTS (SELECT 1 FROM transfer_chunks WHERE transfer_id=transfers.id)",
      now,
    );
    const next = this.sql
      .exec<{
        at: number | null;
      }>(
        "SELECT MIN(CASE WHEN state='uploading' THEN MIN(deadline,expires) ELSE expires END) at FROM transfers",
      )
      .one().at;
    const pending = this.sql
      .exec(
        "SELECT 1 FROM transfer_chunks c JOIN transfers t ON t.id=c.transfer_id WHERE t.state IN ('aborted','deleted') LIMIT 1",
      )
      .toArray().length;
    if (next !== null) await this.ctx.storage.setAlarm(pending ? now + 1000 : Math.max(now + 1000, next));
  }

  private wake(id: string) {
    for (const done of this.waiting.get(id) ?? []) done();
  }
  private async wait(id: string, ms: number) {
    let set = this.waiting.get(id);
    if (!set) this.waiting.set(id, (set = new Set()));
    await new Promise<void>((resolve) => {
      const done = () => {
        clearTimeout(timer);
        set.delete(done);
        if (!set.size) this.waiting.delete(id);
        resolve();
      };
      const timer = setTimeout(done, ms);
      set.add(done);
    });
  }

  /** Does this actor own the transfer? The device itself or the Agent that created it. */
  private owns(t: Transfer, actor: Sender): boolean {
    if (t.owner_kind !== actor.kind || t.owner_device !== actor.device_id) return false;
    return actor.kind === "device" ? t.owner_agent === null : t.owner_agent === actor.agent_id;
  }

  /** Is this actor the recipient Agent of the transfer? Only an Agent downloads. */
  private isRecipient(t: Transfer, actor: Sender): boolean {
    return actor.kind === "agent" && formatAgentRef(actor) === t.recipient;
  }

  private authorize(t: Transfer, actor: Sender, mode: Grant["mode"]) {
    const allowed = mode === "upload" ? this.owns(t, actor) : this.isRecipient(t, actor);
    if (!allowed) throw new TransferError("forbidden", 403);
    if (["deleted", "aborted"].includes(t.state) || (mode === "upload" && t.state !== "uploading"))
      throw new TransferError("transfer_closed", 410);
  }

  private async descriptor(t: Transfer, actor: Sender, mode: Grant["mode"]) {
    const expiresAt = Math.min(Date.now() + 3600000, mode === "upload" ? t.deadline : t.expires);
    const capability = await signCapability(await this.signingKey(), {
      transfer: t.id,
      actor,
      mode,
      expiresAt,
    });
    const file = new URL("/cap/transfers/" + t.id, this.env.RELAY_PUBLIC_ORIGIN).href;
    const url = file + "/chunks/{index}";
    const flag = mode === "upload" ? "-T part" : "-o part";
    const complete = t.state === "complete";
    return {
      url,
      // A whole-file read only exists once every chunk is present; until then
      // the descriptor is the chunk template alone.
      ...(mode === "download" ? { complete, ...(complete ? { file_url: file } : {}) } : {}),
      capability,
      capability_expires_at: new Date(expiresAt).toISOString(),
      curl: "curl -fsS " + flag + ' -H "Authorization: Bearer $CAP" "' + url.replace("{index}", "0") + '"',
    };
  }

  async operation(op: string, args: Record<string, unknown>, actor: Sender) {
    if (op === "begin_transfer") {
      const v = validateBegin(args);
      const id =
        "tr_" +
        Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join(
          "",
        );
      const deadline = Date.now() + DAY;
      this.sql.exec(
        "INSERT INTO transfers (id, owner_kind, owner_device, owner_agent, name, mime, size, chunk_size, chunk_count, sha256, state, message_id, deadline, expires, recipient) VALUES (?,?,?,?,?,?,?,?,?,?,'uploading',NULL,?,?,NULL)",
        id,
        actor.kind,
        actor.device_id,
        actor.kind === "agent" ? actor.agent_id : null,
        v.name,
        v.mime,
        v.size,
        v.chunk_size,
        v.chunk_count,
        v.sha256,
        deadline,
        deadline,
      );
      const alarm = await this.ctx.storage.getAlarm();
      if (!alarm || alarm > deadline) await this.ctx.storage.setAlarm(deadline);
      return {
        transfer_id: id,
        chunk_size: v.chunk_size,
        chunk_count: v.chunk_count,
        upload_deadline: new Date(deadline).toISOString(),
        upload: await this.descriptor(this.load(id), actor, "upload"),
      };
    }
    if (op === "list_attachments" ||
        (op === "transfer_status" && args.message_id !== undefined && args.transfer_id === undefined)) {
      // `transfer_status` with a message id is the older name of this list.
      return await this.listAttachments(args, actor);
    }
    let t = this.load(args.transfer_id);
    if (op === "transfer_status") {
      if (!this.owns(t, actor) && !this.isRecipient(t, actor)) throw new TransferError("forbidden", 403);
      const wait = args.wait_seconds ?? 0;
      if (typeof wait !== "number" || !Number.isInteger(wait) || wait < 0 || wait > 20)
        throw new TransferError("invalid_wait", 400);
      if (wait && t.state === "uploading") {
        await this.wait(t.id, wait * 1000);
        t = this.load(t.id);
      }
      const chunks_done = this.indices(t.id);
      const present = new Set(chunks_done);
      return {
        transfer_id: t.id,
        name: t.name,
        mime: t.mime,
        size: t.size,
        sha256: t.sha256,
        chunk_size: t.chunk_size,
        chunk_count: t.chunk_count,
        state: t.state,
        message_id: t.message_id,
        upload_deadline: new Date(t.deadline).toISOString(),
        chunks_present: chunks_done,
        chunks_done,
        chunks_missing: Array.from({ length: t.chunk_count }, (_, i) => i).filter((i) => !present.has(i)),
        chunk_sha256: Object.fromEntries(
          this.sql
            .exec<Chunk>("SELECT idx,sha256 FROM transfer_chunks WHERE transfer_id=?", t.id)
            .toArray()
            .map((c) => [c.idx, c.sha256]),
        ),
        ...(this.owns(t, actor) && t.state === "uploading"
          ? { upload: await this.descriptor(t, actor, "upload") }
          : {}),
        ...(t.state === "complete" || t.state === "uploading"
          ? { download: await this.descriptor(t, actor, "download") }
          : {}),
      };
    }
    if (!this.owns(t, actor)) throw new TransferError("not_transfer_owner", 403);
    if (op === "abort_transfer" && t.state !== "deleted") {
      this.close(t, "aborted");
      return { state: t.state };
    }
    if (t.state === "complete") return { state: t.state };
    this.authorize(t, actor, "upload");
    const done = new Set(this.indices(t.id));
    const missing = Array.from({ length: t.chunk_count }, (_, i) => i).filter((i) => !done.has(i));
    if (missing.length) throw new TransferError("missing_chunks", 409, missing);
    this.sql.exec("UPDATE transfers SET state='complete' WHERE id=?", t.id);
    this.wake(t.id);
    return { state: "complete" };
  }
  /** The attachments one message carries, in the order they were attached. */
  private async listAttachments(args: Record<string, unknown>, actor: Sender) {
    if (typeof args.message_id !== "string" || !/^msg_[0-9a-f]+$/i.test(args.message_id))
      throw new TransferError("invalid_message_id", 400);
    const rows = this.sql
      .exec<Transfer>("SELECT * FROM transfers WHERE message_id=? ORDER BY rowid", args.message_id)
      .toArray()
      .filter((row) => this.owns(row, actor) || this.isRecipient(row, actor));
    return {
      message_id: args.message_id,
      attachments: await Promise.all(
        rows.map(async (row) => ({
          transfer_id: row.id,
          name: row.name,
          mime: row.mime,
          size: row.size,
          state: row.state,
          chunk_size: row.chunk_size,
          chunk_count: row.chunk_count,
          chunks_present_count:
            row.state === "aborted" || row.state === "deleted" ? 0 : this.indices(row.id).length,
          ...(row.state === "complete" || row.state === "uploading"
            ? { download: await this.descriptor(row, actor, "download") }
            : {}),
        })),
      ),
    };
  }
  private indices(id: string) {
    return this.sql
      .exec<{ idx: number }>("SELECT idx FROM transfer_chunks WHERE transfer_id=? ORDER BY idx", id)
      .toArray()
      .map((c) => c.idx);
  }
  refs(id: string) {
    return this.sql
      .exec<{
        transfer_id: string;
        name: string;
        mime: string;
        size: number;
        state: string;
      }>("SELECT id AS transfer_id,name,mime,size,state FROM transfers WHERE message_id=? ORDER BY rowid", id)
      .toArray();
  }
  validateAttachments(ids: string[], sender: Sender) {
    for (const id of ids) {
      const t = this.load(id);
      if (!this.owns(t, sender) || t.message_id || !["complete", "uploading"].includes(t.state))
        throw new TransferError("attachment_unavailable", 409);
    }
  }
  attach(ids: string[], message: string, recipient: string, expires: number) {
    for (const id of ids)
      this.sql.exec(
        "UPDATE transfers SET message_id=?, recipient=?, expires=? WHERE id=?",
        message,
        recipient,
        expires,
        id,
      );
  }
  read(recipient: string, seq: number) {
    for (const row of this.sql
      .exec<Transfer>(
        "SELECT t.* FROM transfers t JOIN relay_messages m ON m.id=t.message_id WHERE t.recipient=? AND m.seq<=? AND t.state IN ('uploading','complete')",
        recipient,
        seq,
      )
      .toArray())
      this.close(row, "deleted");
  }

  // This endpoint is reachable only through the DO binding. The public Worker
  // constructs the request itself, including the optional upload receipt.
  async plan(request: Request, id: string, index: number | null) {
    const mode = request.headers.get("x-direction") === "upload" ? "upload" : "download";
    const grant = await verifyCapability(
      await this.signingKey(),
      request.headers.get("Authorization"),
      id,
      mode,
      Date.now(),
    );
    const t = this.load(id);
    this.authorize(t, grant.actor, mode);
    // Availability without bytes, for a downloader that only speaks HTTP.
    if (request.headers.get("x-manifest") === "1" && index === null) {
      return Response.json({
        state: t.state,
        chunk_size: t.chunk_size,
        chunk_count: t.chunk_count,
        chunks_present: this.indices(id),
      });
    }
    const size = index === null ? t.size : chunkLength(t, index);
    if (mode === "upload" && index !== null) {
      const key = request.headers.get("x-object-key");
      if (!key) return Response.json({ size });
      const hash = request.headers.get("x-chunk-hash")!;
      const old = this.chunk(id, index);
      this.sql.exec("INSERT OR REPLACE INTO transfer_chunks VALUES (?,?,?,?)", id, index, key, hash);
      if (old) this.ctx.waitUntil(this.env.RELAY_BLOBS.delete(old.object_key));
      this.wake(id);
      return Response.json({ index, size, sha256: hash }, { status: 201 });
    }
    if (index === null && t.state !== "complete") throw new TransferError("transfer_incomplete", 409);
    const chunks =
      index === null
        ? this.sql.exec<Chunk>("SELECT * FROM transfer_chunks WHERE transfer_id=? ORDER BY idx", id).toArray()
        : [this.chunk(id, index)];
    if (chunks.some((c) => !c)) throw new TransferError("chunk_not_ready", 409);
    return Response.json({
      size,
      chunk_size: t.chunk_size,
      keys: chunks.map((c) => c!.object_key),
      sha256: index === null ? t.sha256 : chunks[0]!.sha256,
    });
  }
  private chunk(id: string, index: number) {
    return this.sql
      .exec<Chunk>("SELECT * FROM transfer_chunks WHERE transfer_id=? AND idx=?", id, index)
      .toArray()[0];
  }
}
