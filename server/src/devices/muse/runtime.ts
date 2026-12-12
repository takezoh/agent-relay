/**
 * The Muse device runtime: the reply scope, the retrieved mark and the Gmail
 * notice. Everything Muse-specific is here; the host only calls the interface.
 */

import { errorToolResult } from "../../adapters/mcp/relay.js";
import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";
import { ROUTER_NAME } from "../../router/client.js";
import { buildMuseMessageNotice, buildMuseNotice, MUSE_UNREAD_PROTOCOL, museMail, unreadRequestNumber } from "./index.js";
import { replyKeyId, scopedReply } from "./reply.js";

export function museRuntime(name: string, ctx: DeviceContext): DeviceRuntime {
  let scanning: Promise<void> | undefined;
  let rescan = false;

  async function scan(): Promise<void> {
    rescan = true;
    if (!scanning) {
      scanning = (async () => {
        while (rescan) {
          rescan = false;
          await scanUnread();
        }
      })().catch(() => {
        // The next notify or hello resync can scan again.
      }).finally(() => {
        scanning = undefined;
      });
    }
    return scanning;
  }

  async function scanUnread(): Promise<void> {
    let cursor: string | null = null;
    do {
      const result = await ctx.call("muse", "list_messages", { unread_only: true, limit: 100, cursor });
      if (result.isError || !Array.isArray(result.structured.messages)) return;
      for (const message of result.structured.messages) {
        if (typeof message?.message_id !== "string" || typeof message.created_at !== "string" ||
            typeof message.body !== "string" || typeof message.from !== "string") continue;
        const request = message.from === ctx.env.MUSE_UNREAD_SENDER
          ? unreadRequestNumber(message.body) : undefined;
        const delivered = request
          ? await notifyStored(message.message_id, message.created_at, request)
          : await notifyMessage(message.message_id, message.created_at);
        if (delivered) {
          // The device delivered the message by email; mark this message read as
          // the daemon does after handing one to its bot.
          await ctx.call("muse", "mark_read", { message_id: message.message_id });
        }
      }
      cursor = typeof result.structured.next_cursor === "string" ? result.structured.next_cursor : null;
    } while (cursor);
  }

  /** True when the request has been delivered by email (now or earlier). */
  async function notifyStored(id: string, createdAt: string, number: string): Promise<boolean> {
    const cutoff = new Date(Date.now() - ctx.settings().retentionSeconds * 1000).toISOString();
    if (!/^msg_[0-9a-f]{12}$/.test(id) || !Number.isFinite(Date.parse(createdAt)) ||
        typeof number !== "string" || number.length !== 16 || !/^[0-9a-f]+$/.test(number)) {
      return false;
    }
    const mail = museMail(ctx.env);
    if (createdAt < cutoff || !mail || !ctx.env.MUSE_UNREAD_SENDER) return false;
    ctx.sql.exec("DELETE FROM muse_requests WHERE occurred < ?", cutoff);
    const claim = ctx.sql.exec(
      "INSERT OR IGNORE INTO muse_requests (id, number, occurred) VALUES (?, ?, ?)",
      id,
      number,
      createdAt,
    );
    if (!claim.rowsWritten) {
      const existing = ctx.sql.exec<{ gmail: number }>("SELECT gmail FROM muse_requests WHERE id=?", id).toArray()[0];
      return existing?.gmail === 1;
    }
    try {
      const from = ctx.env.MUSE_NOTICE_FROM;
      const to = ctx.env.MUSE_NOTICE_TO;
      if (!from || !to) throw new Error("MUSE_NOTICE_FROM/TO missing");
      const raw = buildMuseNotice(id, from, to);
      const receipt = await ctx.env.RELAY_ROUTER.get(ctx.env.RELAY_ROUTER.idFromName(ROUTER_NAME))
        .fetch("https://router.internal/muse-converted/" + id, { method: "POST" });
      if (!receipt.ok) throw new Error("Muse conversion receipt failed");
      await mail(raw);
      ctx.sql.exec("UPDATE muse_requests SET gmail=1 WHERE id=?", id);
      return true;
    } catch {
      return false;
    }
  }

  /** True when any message has been delivered by email (now or earlier). */
  async function notifyMessage(id: string, createdAt: string): Promise<boolean> {
    const cutoff = new Date(Date.now() - ctx.settings().retentionSeconds * 1000).toISOString();
    if (!/^msg_[0-9a-f]{12}$/.test(id) || !Number.isFinite(Date.parse(createdAt))) return false;
    const mail = museMail(ctx.env);
    if (createdAt < cutoff || !mail) return false;
    ctx.sql.exec("DELETE FROM muse_notices WHERE occurred < ?", cutoff);
    const claim = ctx.sql.exec("INSERT OR IGNORE INTO muse_notices (id, occurred) VALUES (?, ?)", id, createdAt);
    if (!claim.rowsWritten) {
      const existing = ctx.sql.exec<{ gmail: number }>("SELECT gmail FROM muse_notices WHERE id=?", id).toArray()[0];
      return existing?.gmail === 1;
    }
    try {
      const from = ctx.env.MUSE_NOTICE_FROM;
      const to = ctx.env.MUSE_NOTICE_TO;
      if (!from || !to) throw new Error("MUSE_NOTICE_FROM/TO missing");
      await mail(buildMuseMessageNotice(id, from, to));
      ctx.sql.exec("UPDATE muse_notices SET gmail=1 WHERE id=?", id);
      return true;
    } catch {
      return false;
    }
  }

  return {
    descriptor: {
      kind: "muse",
      name: () => name,
      agentId: "muse",
      info: () => ({ name: "Muse", platform: "cloudflare-workers", version: "" }),
    },
    tools: () => [],
    async beforeCall(agentId, tool, args) {
      if (agentId !== "muse" || tool !== "send_message") return;
      const keyId = replyKeyId(args.idempotency_key);
      const replyId = typeof args.reply_to === "string" ? args.reply_to : "";
      const request = ctx.sql.exec<{ id: string; number: string }>(
        "SELECT id, number FROM muse_requests WHERE id=? OR id=?",
        replyId,
        keyId,
      ).toArray()[0];
      const decision = scopedReply(args, request, keyId, ctx.env.MUSE_UNREAD_SENDER);
      return decision.ok
        ? undefined
        : errorToolResult({ code: "unread_reply_scope", message: decision.message ?? "Invalid reply.", status: 403 });
    },
    afterCall(agentId, tool, args, result) {
      if (agentId === "muse" && tool === "get_message" && !result.isError && typeof args.message_id === "string") {
        ctx.sql.exec("UPDATE muse_requests SET retrieved=1 WHERE id=?", args.message_id);
      }
    },
    onNotify(agentId) {
      if (agentId === "muse") ctx.waitUntil(scan());
    },
    async onGetMessage(id) {
      if (name !== "remote-mcp") return new Response(null, { status: 404 });
      const delivery = ctx.sql.exec("SELECT gmail, retrieved FROM muse_requests WHERE id=?", id).toArray()[0];
      return Response.json({ router: MUSE_UNREAD_PROTOCOL, device: delivery ?? null });
    },
  };
}
