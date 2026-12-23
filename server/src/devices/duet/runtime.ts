/**
 * The Duet device runtime: the fire port.
 *
 * On notify and on every alarm the device reads the messages its Agent's inbox
 * still has unnotified and fires the owner's scheduled task once for all of
 * them, no more often than the pace allows. It marks them notified only after
 * the API accepted the fire, so what a refused fire or the pace left behind is
 * picked up by a later alarm. The API has no idempotency key: a fire whose
 * answer was lost goes out again, because a duplicate is cheaper than a miss.
 *
 * It never advances the Agent's read position. Without the fire settings it
 * adds nothing to the shared MCP tools.
 */

import { fireRequest, fireTarget, FIRE_INTERVAL_MS, holdAfterFailure } from "./index.js";
import { RELAY_NOTICE } from "../../contract/notice.js";
import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";

/** One fire starts one session for the whole inbox; the rest goes with the next. */
const MAX_IDS = 1000;

export function duetRuntime(
  name: string,
  ctx: DeviceContext,
  send: (request: Request) => Promise<Response> = (request) => fetch(request),
): DeviceRuntime {
  const target = fireTarget(ctx.env);
  let scanning: Promise<void> | undefined;
  let rescan = false;

  function scan(): Promise<void> {
    rescan = true;
    if (!scanning) {
      scanning = (async () => {
        while (rescan) {
          rescan = false;
          await fireUnnotified();
        }
      })().catch(() => {
        // The next alarm scans again.
      }).finally(() => {
        scanning = undefined;
      });
    }
    return scanning;
  }

  async function fireUnnotified(): Promise<void> {
    if (!target || notBefore() > Date.now()) return;
    const ids = await unnotified();
    if (ids.length === 0) return;

    // Held before the request: a restart in the middle must not fire faster.
    hold(FIRE_INTERVAL_MS);
    const response = await send(fireRequest(target, ids));
    void response.body?.cancel().catch(() => undefined);
    if (!response.ok) {
      hold(holdAfterFailure(response.headers.get("retry-after")));
      console.error(`Duet fire refused: HTTP ${response.status}`);
      return;
    }
    for (const messageId of ids) await ctx.call("duet", "mark_notified", { message_id: messageId });
  }

  /** Oldest first. A message Duet already read on its own turn needs no fire. */
  async function unnotified(): Promise<string[]> {
    const ids: string[] = [];
    let cursor: string | null = null;
    do {
      const result = await ctx.call("duet", "list_messages", {
        unnotified_only: true, unread_only: true, limit: 100, cursor,
      });
      if (result.isError || !Array.isArray(result.structured.messages)) break;
      for (const message of result.structured.messages) {
        if (typeof message?.message_id === "string") ids.push(message.message_id);
      }
      cursor = typeof result.structured.next_cursor === "string" ? result.structured.next_cursor : null;
    } while (cursor && ids.length < MAX_IDS);
    return ids;
  }

  function notBefore(): number {
    return ctx.sql.exec<{ not_before: number }>("SELECT not_before FROM duet_fire").toArray()[0]?.not_before ?? 0;
  }

  function hold(ms: number): void {
    ctx.sql.exec("INSERT OR REPLACE INTO duet_fire (singleton, not_before) VALUES (1, ?)", Date.now() + ms);
  }

  return {
    descriptor: {
      kind: "duet",
      name: () => name,
      agentId: "duet",
      info: () => ({ name: "Duet", platform: "cloudflare-workers", version: "" }),
    },
    // The fire carries only the ids, so the delivery text goes with the handshake.
    ...(target ? { instructions: RELAY_NOTICE } : {}),
    tools: () => [],
    async beforeCall() {
      return;
    },
    afterCall() {
      // No post-call state.
    },
    onNotify(agentId) {
      if (target && agentId === "duet") ctx.waitUntil(scan());
    },
    async onAlarm(now) {
      if (!target) return;
      // The port reaches Duet without a call from it, so it stays declared.
      ctx.touch("duet", now);
      await scan();
    },
  };
}
