/**
 * The Dots device runtime: its event stream and its unread scan.
 *
 * The event is the delivery, and it carries only the message id; the Agent's
 * read position is its own and the device never advances it.
 */

import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";
import { RELAY_NOTICE } from "../../contract/notice.js";
import { DotsEvents } from "./index.js";

export function dotsRuntime(name: string, owner: string, ctx: DeviceContext): DeviceRuntime {
  const events = new DotsEvents(ctx.sql, ctx.env, owner);
  let scanning: Promise<void> | undefined;
  let rescan = false;

  async function scanUnnotified(agentId: string): Promise<void> {
    if (!events.active) return;
    let cursor: string | null = null;
    do {
      const result = await ctx.call(agentId, "list_messages", { unnotified_only: true, limit: 100, cursor });
      if (result.isError || !Array.isArray(result.structured.messages)) return;
      for (const message of result.structured.messages) {
        if (typeof message?.message_id !== "string" || typeof message.created_at !== "string") continue;
        events.enqueue(message.message_id, message.created_at);
        // The event is in the outbox: the delivery, and its retries, are its own.
        await ctx.call(agentId, "mark_notified", { message_id: message.message_id });
      }
      cursor = typeof result.structured.next_cursor === "string" ? result.structured.next_cursor : null;
    } while (cursor);
    await ctx.wake();
  }

  function scan(agentId: string): Promise<void> {
    rescan = true;
    if (!scanning) {
      scanning = (async () => {
        while (rescan) {
          rescan = false;
          await scanUnnotified(agentId);
        }
      })().catch(() => {
        // The next alarm or router resync can reread the inbox.
      }).finally(() => {
        scanning = undefined;
      });
    }
    return scanning;
  }

  return {
    descriptor: {
      kind: "dots",
      name: () => name,
      agentId: "dots",
      info: () => ({ name: "Dots", platform: "cloudflare-workers", version: "" }),
    },
    tools: () => [],
    instructions: RELAY_NOTICE,
    async beforeCall() {
      return;
    },
    afterCall() {
      // No post-call state.
    },
    events: (method, params, id) => events.handle(method, params, id),
    onNotify(agentId) {
      if (agentId === "dots" && events.active) ctx.waitUntil(scan(agentId));
    },
    async onRequest() {
      await ctx.wake();
      if (events.active) ctx.waitUntil(ctx.ensureLink().then(() => undefined).catch(() => undefined));
    },
    async onAlarm(now) {
      if (!events.active) return;
      ctx.touch("dots", now);
      await scan("dots");
    },
    drain: (retentionSeconds) => events.drain(retentionSeconds),
    nextAlarm: () => events.nextAlarm,
  };
}
