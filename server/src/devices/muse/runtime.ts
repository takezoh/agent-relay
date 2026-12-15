/**
 * The Muse device runtime: the email port.
 *
 * The device reads the messages its Agent's inbox still has unnotified, on
 * notify and on every request, and delivers one notification per message
 * through its port (email): the message id and the text every delivery
 * carries. It then marks the message notified, which is what stops a second
 * send.
 *
 * It never advances the Agent's read position: whether a message is read
 * belongs to the Agent, which acknowledges it — and which also reads its unread
 * inbox on its own turns, so a notification that never went out is still seen.
 */

import { buildMuseMessageNotice, museMail } from "./index.js";
import { RELAY_NOTICE } from "../../contract/notice.js";
import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";

export function museRuntime(name: string, ctx: DeviceContext): DeviceRuntime {
  let scanning: Promise<void> | undefined;
  let rescan = false;

  async function scan(): Promise<void> {
    rescan = true;
    if (!scanning) {
      scanning = (async () => {
        while (rescan) {
          rescan = false;
          await scanUnnotified();
        }
      })().catch(() => {
        // The next notify or hello resync can scan again.
      }).finally(() => {
        scanning = undefined;
      });
    }
    return scanning;
  }

  async function scanUnnotified(): Promise<void> {
    let cursor: string | null = null;
    do {
      const result = await ctx.call("muse", "list_messages", { unnotified_only: true, limit: 100, cursor });
      if (result.isError || !Array.isArray(result.structured.messages)) return;
      for (const message of result.structured.messages) {
        if (typeof message?.message_id !== "string" || typeof message.created_at !== "string") continue;
        // A failed send stops the scan and leaves the message unnotified, so the
        // next scan offers it again. A duplicate is cheaper than a miss: the
        // Agent sees the same message id and its state says whether it is read.
        if (!await notifyMessage({ message_id: message.message_id, created_at: message.created_at })) return;
      }
      cursor = typeof result.structured.next_cursor === "string" ? result.structured.next_cursor : null;
    } while (cursor);
  }

  /** True once the mail was accepted and the message marked notified. */
  async function notifyMessage(message: { message_id: string; created_at: string }): Promise<boolean> {
    const cutoff = new Date(Date.now() - ctx.settings().retentionSeconds * 1000).toISOString();
    if (!/^msg_[0-9a-f]{12}$/.test(message.message_id) || !Number.isFinite(Date.parse(message.created_at))) return true;
    if (message.created_at < cutoff) return true;
    const mail = museMail(ctx.env);
    const fromAddress = ctx.env.MUSE_NOTICE_FROM;
    const toAddress = ctx.env.MUSE_NOTICE_TO;
    if (!mail || !fromAddress || !toAddress) return false;

    try {
      await mail(buildMuseMessageNotice({
        id: message.message_id,
        fromAddress,
        toAddress,
      }));
    } catch {
      return false;
    }
    await ctx.call("muse", "mark_notified", { message_id: message.message_id });
    return true;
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
      "list_messages",
      "get_message",
      "acknowledge",
      "mark_read",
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
    instructions: RELAY_NOTICE,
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
