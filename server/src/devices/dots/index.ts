import { constantTimeEqual } from "../../shared/identity.js";
import { rpcError, rpcResult, type JsonRpcId } from "../../adapters/mcp/jsonrpc.js";

const EVENT = "inbox.unread";
const DAY = 86_400_000;
const ROTATION_MS = 300_000;
const VERIFICATION_MS = 3_600_000;
const TIMEOUT_MS = 10_000;

export const DOTS_SCHEMA = [
  `CREATE TABLE IF NOT EXISTS dots_subscriptions (
    id TEXT PRIMARY KEY, url TEXT NOT NULL, secret TEXT NOT NULL, starts INTEGER NOT NULL,
    expires INTEGER NOT NULL, verified INTEGER NOT NULL, old_secret TEXT, rotation INTEGER
  )`,
  `CREATE TABLE IF NOT EXISTS dots_outbox (
    subscription TEXT NOT NULL, message_id TEXT NOT NULL, event_id TEXT NOT NULL,
    occurred TEXT NOT NULL, attempt INTEGER NOT NULL, due INTEGER,
    PRIMARY KEY (subscription, message_id)
  )`,
  "CREATE INDEX IF NOT EXISTS dots_outbox_due ON dots_outbox (due) WHERE due IS NOT NULL",
  "CREATE INDEX IF NOT EXISTS dots_outbox_occurred ON dots_outbox (occurred)",
];

const eventDefinition = {
  name: EVENT,
  description: "A new message reached this inbox. Only the message id is delivered; process the message according to the approved flow.",
  delivery: ["webhook"],
  inputSchema: { type: "object", properties: {}, additionalProperties: false },
  payloadSchema: {
    type: "object",
    properties: { message_id: { type: "string" } },
    required: ["message_id"],
    additionalProperties: false,
  },
};

type Subscription = {
  id: string; url: string; secret: string; starts: number; expires: number; verified: number;
  old_secret: string | null; rotation: number | null;
};

type Job = {
  subscription: string; message_id: string; event_id: string; occurred: string; attempt: number; due: number;
};

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function signingKey(secret: unknown): Uint8Array<ArrayBuffer> | null {
  if (typeof secret !== "string" || !/^whsec_[A-Za-z0-9+/]{32,86}={0,2}$/.test(secret)) return null;
  try {
    const bytes = Uint8Array.from(atob(secret.slice(6)), (byte) => byte.charCodeAt(0));
    return bytes.length >= 24 && bytes.length <= 64 ? bytes : null;
  } catch {
    return null;
  }
}

function allowedUrl(env: RelayEnv, raw: unknown): URL | null {
  if (typeof raw !== "string" || raw.length > 2048) return null;
  try {
    const url = new URL(raw);
    const hosts = (env.DOTS_CALLBACK_HOSTS ?? "").split(",").map((host) => host.trim().toLowerCase());
    const dnsName = /^(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$/;
    const local = /(?:^|\.)(?:localhost|local|internal|test|invalid|example|onion|arpa)$/;
    return url.protocol === "https:" && !url.port && !url.username && !url.password && !url.hash &&
      dnsName.test(url.hostname) && !local.test(url.hostname) && hosts.includes(url.hostname) ? url : null;
  } catch {
    return null;
  }
}

export function dotsOwnerAllowed(env: RelayEnv, owner: string): boolean {
  return owner !== "" && (env.DOTS_ACCESS_SUBJECTS ?? "").split(",").map((subject) => subject.trim()).includes(owner);
}

export async function sha256(input: string): Promise<string> {
  const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(input));
  return Array.from(new Uint8Array(hash), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

async function signature(secret: string, input: string): Promise<string> {
  const bytes = signingKey(secret);
  if (!bytes) throw new Error("Invalid signing key");
  const key = await crypto.subtle.importKey("raw", bytes, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const mac = await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(input));
  return `v1,${btoa(String.fromCharCode(...new Uint8Array(mac)))}`;
}

export class DotsEvents {
  private lifecycle: Promise<unknown> = Promise.resolve();

  constructor(private sql: SqlStorage, private env: RelayEnv, private owner: string) {}

  handle(method: string, params: Record<string, unknown>, id: JsonRpcId) {
    // Subscribe and unsubscribe can overlap while a callback challenge is in flight.
    const operation = this.lifecycle.then(() => this.apply(method, params, id));
    this.lifecycle = operation.catch(() => undefined);
    return operation;
  }

  private async apply(method: string, params: Record<string, unknown>, rpcId: JsonRpcId) {
    if (!dotsOwnerAllowed(this.env, this.owner)) return rpcError(rpcId, -32000, "Dots access revoked");
    if (method === "events/list") return rpcResult(rpcId, { events: [eventDefinition] });
    if (method !== "events/subscribe" && method !== "events/unsubscribe") {
      return rpcError(rpcId, -32601, `Method not found: ${method}`);
    }
    const { name, arguments: args, delivery, ttlMs, cursor } = params;
    if (name !== EVENT || !record(args) || Object.keys(args).length || !record(delivery) || delivery.mode !== "webhook") {
      return rpcError(rpcId, -32602, "Expected inbox.unread, empty arguments, and webhook delivery");
    }
    const url = allowedUrl(this.env, delivery.url);
    if (!url) return rpcError(rpcId, -32015, "CallbackEndpointError", { reason: "destination_rejected" });
    const id = `sub_${await sha256(JSON.stringify([this.owner, url.href, name, {}]))}`;
    if (method === "events/unsubscribe") {
      this.remove(id);
      return rpcResult(rpcId, {});
    }
    const secret = delivery.secret;
    if (typeof secret !== "string" || !signingKey(secret) ||
      (ttlMs != null && (typeof ttlMs !== "number" || !Number.isSafeInteger(ttlMs) || ttlMs <= 0)) ||
      (cursor != null && typeof cursor !== "string")) {
      return rpcError(rpcId, -32602, "Invalid secret, ttlMs, or cursor");
    }
    const now = Date.now();
    const previous = this.get(id);
    const active = previous && previous.expires > now ? previous : undefined;
    if (!active && this.sql.exec<{ count: number }>(
      "SELECT count(*) AS count FROM dots_subscriptions WHERE expires > ?", now,
    ).one().count >= 32) return rpcError(rpcId, -32000, "Dots subscription limit reached");

    let verified = previous?.verified ?? 0;
    if (verified + VERIFICATION_MS <= now || previous?.secret !== secret) {
      const reason = await this.verify(url, id, secret);
      if (reason) return rpcError(rpcId, -32015, "CallbackEndpointError", { reason });
      verified = Date.now();
    }
    const expires = Date.now() + Math.min(typeof ttlMs === "number" ? ttlMs : DAY, DAY);
    const rotated = active && active.secret !== secret;
    if (!active) this.remove(id);
    this.sql.exec(
      `INSERT OR REPLACE INTO dots_subscriptions
       (id, url, secret, starts, expires, verified, old_secret, rotation) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
      id, url.href, secret, active?.starts ?? Date.now(), expires, verified,
      rotated ? active.secret : active?.old_secret ?? null,
      rotated ? Date.now() + ROTATION_MS : active?.rotation ?? null,
    );
    return rpcResult(rpcId, { id, refreshBefore: new Date(expires).toISOString(), cursor: null, truncated: false });
  }

  private async verify(url: URL, id: string, secret: string): Promise<string | null> {
    const challenge = crypto.randomUUID();
    const signal = AbortSignal.timeout(TIMEOUT_MS);
    try {
      const { response, status } = await this.post(url, id, [secret], `msg_verification_${crypto.randomUUID()}`,
        { type: "verification", challenge }, signal);
      const accepted = status >= 200 && status < 300;
      const body = accepted ? await smallJson(response) : null;
      if (!accepted) await response.body?.cancel();
      return !signal.aborted && record(body) && typeof body.challenge === "string" &&
        constantTimeEqual(challenge, body.challenge) ? null : "challenge_failed";
    } catch {
      return signal.aborted ? "timeout" : "challenge_failed";
    }
  }

  private async post(
    url: URL, id: string, secrets: string[], eventId: string, payload: object, signal: AbortSignal, stillActive = () => true,
  ) {
    const body = JSON.stringify(payload);
    if (new TextEncoder().encode(body).byteLength > 262_144) throw new Error("Event too large");
    const timestamp = String(Math.floor(Date.now() / 1000));
    const signatures = await Promise.all(secrets.map((secret) => signature(secret, `${eventId}.${timestamp}.${body}`)));
    const proxy = new URL(this.env.DOTS_EGRESS_URL ?? "");
    const token = this.env.DOTS_EGRESS_TOKEN;
    if (proxy.protocol !== "https:" || proxy.username || proxy.password || !token) throw new Error("Dots egress is unconfigured");
    if (!stillActive() || !dotsOwnerAllowed(this.env, this.owner)) throw new Error("Dots access revoked");
    const response = await fetch(proxy, {
      method: "POST",
      redirect: "manual",
      signal,
      headers: {
        "content-type": "application/json",
        authorization: `Bearer ${token}`,
      },
      body: JSON.stringify({
        url: url.href,
        body,
        headers: {
          "webhook-id": eventId,
          "webhook-timestamp": timestamp,
          "webhook-signature": signatures.join(" "),
          "X-MCP-Subscription-Id": id,
        },
      }),
    });
    // Statuses from an intermediary are transport errors, including its own 410/413.
    const status = Number(response.headers.get("x-dots-callback-status"));
    if (!response.ok || !Number.isInteger(status) || status < 200 || status > 599) {
      void response.body?.cancel().catch(() => undefined);
      throw new Error("Dots egress unavailable");
    }
    return { response, status };
  }

  get active(): boolean {
    return dotsOwnerAllowed(this.env, this.owner) && this.sql.exec(
      "SELECT 1 FROM dots_subscriptions WHERE expires > ? LIMIT 1", Date.now(),
    ).toArray().length > 0;
  }

  enqueue(messageId: string, occurred: string): void {
    const now = Date.now();
    if (!dotsOwnerAllowed(this.env, this.owner)) return;
    this.sql.exec(
      `INSERT OR IGNORE INTO dots_outbox
       SELECT id, ?, ?, ?, 0, ? FROM dots_subscriptions WHERE starts <= ? AND expires > ?`,
      messageId, `evt_${crypto.randomUUID()}`, occurred, now, Date.parse(occurred), now,
    );
  }

  get nextAlarm(): number | null {
    return this.sql.exec<{ next: number | null }>(
      `SELECT min(value) AS next FROM (
        SELECT min(due) AS value FROM dots_outbox UNION ALL SELECT min(expires) FROM dots_subscriptions
      )`,
    ).one().next;
  }

  async drain(retentionSeconds: number): Promise<void> {
    const now = Date.now();
    const stale = this.sql.exec<{ id: string }>("SELECT id FROM dots_subscriptions WHERE expires <= ?", now).toArray();
    for (const { id } of stale) this.remove(id);
    if (!dotsOwnerAllowed(this.env, this.owner)) {
      this.sql.exec("DELETE FROM dots_outbox");
      this.sql.exec("DELETE FROM dots_subscriptions");
      return;
    }
    this.sql.exec("UPDATE dots_subscriptions SET old_secret = NULL, rotation = NULL WHERE rotation <= ?", now);
    const cutoff = new Date(now - retentionSeconds * 1000).toISOString();
    this.sql.exec("DELETE FROM dots_outbox WHERE occurred < ?", cutoff);
    const jobs = this.sql.exec<Job>("SELECT * FROM dots_outbox WHERE due <= ? ORDER BY due LIMIT 16", now).toArray();
    await Promise.all(jobs.map((job) => this.deliver(job)));
  }

  private async deliver(job: Job): Promise<void> {
    const subscription = this.get(job.subscription);
    if (!subscription || subscription.expires <= Date.now()) return;
    const url = allowedUrl(this.env, subscription.url);
    if (!url) {
      this.remove(subscription.id);
      return;
    }
    const secrets = [subscription.secret];
    if (subscription.old_secret && (subscription.rotation ?? 0) > Date.now()) secrets.push(subscription.old_secret);
    let retry = true;
    try {
      const { response, status } = await this.post(url, subscription.id, secrets, job.event_id, {
        eventId: job.event_id, name: EVENT, timestamp: job.occurred, data: { message_id: job.message_id }, cursor: null,
      }, AbortSignal.timeout(TIMEOUT_MS), () => {
        const current = this.get(subscription.id);
        return current !== undefined && current.secret === subscription.secret && current.expires > Date.now() &&
          this.sql.exec("SELECT 1 FROM dots_outbox WHERE subscription = ? AND message_id = ? AND event_id = ?",
            job.subscription, job.message_id, job.event_id).toArray().length > 0;
      });
      retry = status === 408 || status === 429 || status >= 500;
      void response.body?.cancel().catch(() => undefined);
      if (status === 410) {
        const current = this.get(subscription.id);
        if (current?.starts === subscription.starts && current.expires === subscription.expires) this.remove(subscription.id);
        return;
      }
    } catch {
      // Transport failures are retried with the original event ID.
    }
    const attempt = job.attempt + 1;
    const due = retry && attempt < 5 ? Date.now() + 5000 * 2 ** (attempt - 1) : null;
    this.sql.exec("UPDATE dots_outbox SET attempt = ?, due = ? WHERE subscription = ? AND event_id = ?",
      attempt, due, subscription.id, job.event_id);
  }

  private get(id: string): Subscription | undefined {
    return this.sql.exec<Subscription>("SELECT * FROM dots_subscriptions WHERE id = ?", id).toArray()[0];
  }

  private remove(id: string): void {
    this.sql.exec("DELETE FROM dots_outbox WHERE subscription = ?", id);
    this.sql.exec("DELETE FROM dots_subscriptions WHERE id = ?", id);
  }
}

async function smallJson(response: Response): Promise<unknown> {
  const reader = response.body?.getReader();
  if (!reader) return null;
  const decoder = new TextDecoder();
  let total = 0;
  let body = "";
  try {
    for (;;) {
      const chunk = await reader.read();
      if (chunk.done) return JSON.parse(body + decoder.decode());
      total += chunk.value.byteLength;
      if (total > 1024) return null;
      body += decoder.decode(chunk.value, { stream: true });
    }
  } finally {
    void reader.cancel().catch(() => undefined);
  }
}
