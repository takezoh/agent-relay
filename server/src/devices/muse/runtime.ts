/**
 * The Muse device runtime: the email port.
 *
 * The device reads its Agent's inbox on notify and delivers each message through
 * its port (email): the exact subject and body, framed by a random boundary. It
 * marks the message read after the email is accepted. The device fetches the
 * message's small attachments and puts them in the email; larger or unfinished
 * ones stay in Relay and are named by transfer id for transfer_status.
 */

import { buildMuseMessageNotice, museMail, type MuseAttachmentFile, type MuseAttachmentRef } from "./index.js";
import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";

/** The device puts small attachments in the email; larger ones stay in Relay. */
const MAX_ATTACHMENT_BYTES = 10 * 1024 * 1024;
const MAX_TOTAL_ATTACHMENT_BYTES = 15 * 1024 * 1024;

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
        if (typeof message?.message_id !== "string" || typeof message.created_at !== "string" ||
            typeof message.body !== "string" || typeof message.from !== "string" || typeof message.to !== "string") continue;
        const delivered = await notifyMessage({
          message_id: message.message_id,
          created_at: message.created_at,
          subject: typeof message.subject === "string" ? message.subject : undefined,
          body: message.body,
          from: message.from,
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

  /** Fetch the small attachments of one message; null means retry the delivery. */
  async function fetchAttachments(refs: readonly MuseAttachmentRef[]): Promise<MuseAttachmentFile[] | null> {
    const files: MuseAttachmentFile[] = [];
    let total = 0;
    for (const ref of refs) {
      if (ref.state !== "complete" || ref.size > MAX_ATTACHMENT_BYTES || total + ref.size > MAX_TOTAL_ATTACHMENT_BYTES) continue;
      try {
        const status = await ctx.call("muse", "transfer_status", { transfer_id: ref.transfer_id });
        if (status.isError) return null;
        const state = status.structured;
        if (state.state !== "complete") continue;
        const download = state.download;
        if (typeof download !== "object" || download === null) continue;
        const descriptor = download as Record<string, unknown>;
        if (typeof descriptor.file_url !== "string" || typeof descriptor.capability !== "string") continue;
        const response = await fetch(descriptor.file_url, {
          headers: { authorization: `Bearer ${descriptor.capability}` },
        });
        if (!response.ok) return null;
        const data = new Uint8Array(await response.arrayBuffer());
        if (data.byteLength > MAX_ATTACHMENT_BYTES || total + data.byteLength > MAX_TOTAL_ATTACHMENT_BYTES) continue;
        if (typeof state.sha256 === "string" && state.sha256) {
          const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", data));
          const hex = Array.from(digest, (b) => b.toString(16).padStart(2, "0")).join("");
          if (hex !== state.sha256.toLowerCase()) return null;
        }
        files.push({ transfer_id: ref.transfer_id, name: ref.name, mime: ref.mime, data });
        total += data.byteLength;
      } catch {
        return null;
      }
    }
    return files;
  }

  /** True when this message has been delivered by email (now or earlier). */
  async function notifyMessage(message: {
    message_id: string;
    created_at: string;
    subject: string | undefined;
    body: string;
    from: string;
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

    const files = await fetchAttachments(message.attachments);
    if (!files) return false;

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
        ...(message.subject === undefined ? {} : { subject: message.subject }),
        body: message.body,
        fromAddress,
        toAddress,
        attachments: message.attachments,
        files,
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
