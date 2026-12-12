/**
 * The Muse device runtime: the reply scope, the retrieved mark and the Gmail
 * notice. Everything Muse-specific is here; the host only calls the interface.
 */

import { errorToolResult } from "../../adapters/mcp/relay.js";
import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";
import { ROUTER_NAME } from "../../router/client.js";
import { buildMuseNotice, MUSE_UNREAD_PROTOCOL, museMail } from "./index.js";
import { replyKeyId, scopedReply } from "./reply.js";

export function museRuntime(name: string, ctx: DeviceContext): DeviceRuntime {
  async function notifyStored(id: string, createdAt: string, number: string): Promise<Response> {
    const cutoff = new Date(Date.now() - ctx.settings().retentionSeconds * 1000).toISOString();
    if (!/^msg_[0-9a-f]{12}$/.test(id) || !Number.isFinite(Date.parse(createdAt)) ||
        typeof number !== "string" || number.length !== 16 || !/^[0-9a-f]+$/.test(number)) {
      return new Response(null, { status: 400 });
    }
    const mail = museMail(ctx.env);
    if (createdAt >= cutoff && mail && ctx.env.MUSE_UNREAD_SENDER) {
      ctx.sql.exec("DELETE FROM muse_requests WHERE occurred < ?", cutoff);
      const claim = ctx.sql.exec(
        "INSERT OR IGNORE INTO muse_requests (id, number, occurred) VALUES (?, ?, ?)",
        id,
        number,
        createdAt,
      );
      if (claim.rowsWritten) {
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
        } catch {
          return new Response(null, { status: 502 });
        }
      }
    }
    return new Response(null, { status: 204 });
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
    async onStored(id, createdAt, number) {
      return notifyStored(id, createdAt, number);
    },
    async onGetMessage(id) {
      if (name !== "remote-mcp") return new Response(null, { status: 404 });
      const delivery = ctx.sql.exec("SELECT gmail, retrieved FROM muse_requests WHERE id=?", id).toArray()[0];
      return Response.json({ router: MUSE_UNREAD_PROTOCOL, device: delivery ?? null });
    },
  };
}
