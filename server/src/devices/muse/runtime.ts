/**
 * The Muse device runtime: the email port.
 *
 * The device reads its Agent's inbox on notify and delivers each message through
 * its port (email): the message body as the mail body, with the reply target. It
 * marks the message read after the email is accepted.
 */

import { buildMuseMessageNotice, museMail, type MuseAttachmentRef } from "./index.js";
import { parseSender, type Sender } from "../../contract/agent.js";
import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";

function attachmentRefs(raw: unknown): MuseAttachmentRef[] {
  if (!Array.isArray(raw)) return [];
  return raw.filter((entry): entry is MuseAttachmentRef => {
    if (typeof entry !== "object" || entry === null) return false;
    const value = entry as Record<string, unknown>;
    return (
      typeof value.transfer_id === "string" && /^tr_[a-f0-9]{32}$/.test(value.transfer_id) &&
      typeof value.name === "string" && typeof value.mime === "string" &&
      typeof value.size === "number" && typeof value.state === "string"
    );
  });
}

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
        const from = parseSender(message?.from);
        if (typeof message?.message_id !== "string" || typeof message.created_at !== "string" ||
            typeof message.body !== "string" || !from || typeof message.to !== "string") continue;
        const delivered = await notifyMessage({
          message_id: message.message_id,
          created_at: message.created_at,
          body: message.body,
          from,
          to: message.to,
          attachments: attachmentRefs(message.attachments),
        });
        if (delivered) {
          // The device delivered the message through its port; mark it read as
          // the daemon does after handing a message to its bot.
          await ctx.call("muse", "mark_read", { message_id: message.message_id });
        }
      }
      cursor = typeof result.structured.next_cursor === "string" ? result.structured.next_cursor : null;
    } while (cursor);
  }

  /** True when this message has been delivered by email (now or earlier). */
  async function notifyMessage(message: {
    message_id: string;
    created_at: string;
    body: string;
    from: Sender;
    to: string;
    attachments: MuseAttachmentRef[];
  }): Promise<boolean> {
    const cutoff = new Date(Date.now() - ctx.settings().retentionSeconds * 1000).toISOString();
    if (!/^msg_[0-9a-f]{12}$/.test(message.message_id) || !Number.isFinite(Date.parse(message.created_at))) return false;
    if (message.created_at < cutoff) return false;
    const mail = museMail(ctx.env);
    const fromAddress = ctx.env.MUSE_NOTICE_FROM;
    const toAddress = ctx.env.MUSE_NOTICE_TO;
    if (!mail || !fromAddress || !toAddress) return false;

    ctx.sql.exec("DELETE FROM muse_notices WHERE occurred < ?", cutoff);
    const claim = ctx.sql.exec(
      "INSERT OR IGNORE INTO muse_notices (id, occurred) VALUES (?, ?)",
      message.message_id,
      message.created_at,
    );
    if (!claim.rowsWritten) {
      const existing = ctx.sql.exec<{ gmail: number }>("SELECT gmail FROM muse_notices WHERE id=?", message.message_id).toArray()[0];
      return existing?.gmail === 1;
    }
    try {
      await mail(buildMuseMessageNotice({
        id: message.message_id,
        from: message.from,
        to: message.to,
        body: message.body,
        fromAddress,
        toAddress,
        attachments: message.attachments,
      }));
      ctx.sql.exec("UPDATE muse_notices SET gmail=1 WHERE id=?", message.message_id);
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
    allowedOps: [
      "list_agents",
      "list_devices",
      "send_message",
      "get_device_tools",
      "call_device_tool",
      "begin_transfer",
      "transfer_status",
      "list_attachments",
      "complete_transfer",
      "abort_transfer",
      "allocate_handoff",
      "get_handoff_status",
    ],
    tools: () => [],
    async beforeCall() {
      return;
    },
    afterCall() {
      // No post-call state.
    },
    onNotify(agentId) {
      if (agentId === "muse") ctx.waitUntil(scan());
    },
  };
}
