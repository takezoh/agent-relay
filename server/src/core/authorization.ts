/**
 * Principal and authorisation rules. Pure.
 *
 * The principal is derived from the verified credential only: a device id is
 * never taken from a tool argument or a WebSocket frame (design F10 — the
 * sender handle in Orca is a self-declaration, not authentication).
 *
 * Phase 1 scope: one principal sees exactly its own device, its bots and its
 * messages. There is no cross-device visibility yet; when the account model for remote principals
 * is decided, the only function that has to change is `visibleDeviceIds`.
 */

export type AuthVia = "stub" | "access-jwt";

export interface Principal {
  /** Stable id every stored row is scoped by: `stub:<client id>` / `access:<client id>`. */
  deviceId: string;
  /** Access service token id (or user email when Access issued a user token). */
  clientId: string;
  via: AuthVia;
}

export interface Denied {
  ok: false;
  status: number;
  code: string;
  message: string;
}

export interface Allowed {
  ok: true;
  /** The named device, or every device this principal can see when omitted. */
  deviceIds: string[];
}

/** Devices this principal may read. Currently exactly its own. */
export function visibleDeviceIds(principal: Principal): string[] {
  return [principal.deviceId];
}

export function canSeeDevice(principal: Principal, deviceId: string): boolean {
  return visibleDeviceIds(principal).includes(deviceId);
}

/**
 * Resolve the device_id argument of a tool (e.g. `list_bots`) against the
 * principal. Omitting it means "every device I can see"; naming another device
 * is refused rather than silently ignored.
 */
export function resolveDeviceScope(
  principal: Principal,
  requested: unknown,
): Allowed | Denied {
  if (requested === undefined || requested === null || requested === "") {
    return { ok: true, deviceIds: visibleDeviceIds(principal) };
  }
  if (typeof requested !== "string") {
    return {
      ok: false,
      status: 400,
      code: "invalid_device_id",
      message: "device_id must be a string.",
    };
  }
  if (!canSeeDevice(principal, requested)) {
    return {
      ok: false,
      status: 403,
      code: "device_not_visible",
      message: "This device is not visible to the authenticated principal.",
    };
  }
  return { ok: true, deviceIds: [requested] };
}

export function canSeeBot(principal: Principal, bot: { device_id: string }): boolean {
  return canSeeDevice(principal, bot.device_id);
}

export interface MessageOwner {
  device_id: string;
}

export function canSeeMessage(principal: Principal, record: MessageOwner): boolean {
  return canSeeDevice(principal, record.device_id);
}

export interface BotRecord {
  device_id: string;
  bot_id: string;
  name: string;
  specialty?: string;
  /** `orca bot list` says the bot is paused. It is still delivered to. */
  paused?: boolean;
}

export type ResolvedBot =
  | { ok: true; bot: BotRecord }
  | { ok: false; status: number; code: string; message: string };

/**
 * Destination resolution: only a bot UUID present in the *authenticated
 * device's* snapshot can be addressed. A bot that belongs to another device is
 * reported as unknown, so the tool is not an existence oracle.
 */
export function resolveBotRecipient(input: {
  principal: Principal;
  bots: readonly BotRecord[];
  botId: string;
}): ResolvedBot {
  const bot = input.bots.find((candidate) => candidate.bot_id === input.botId);
  if (!bot || !canSeeBot(input.principal, bot)) {
    return {
      ok: false,
      status: 404,
      code: "unknown_bot",
      message:
        "No bot with this id on this device. Refresh list_bots; ids come from the daemon snapshot of orca bot list --json.",
    };
  }
  return { ok: true, bot };
}
