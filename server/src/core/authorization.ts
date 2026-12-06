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

/**
 * `RELAY_MCP_ADMINS` — the principals that may address every device over
 * `/mcp` (never over `/ws/device`).
 *
 * An entry is either `access:<client id>` (the Service Token client id, i.e.
 * the same value the Worker turns into `deviceId`) or an email address (an
 * Access user JWT, compared case-insensitively). Anything else — a bare client
 * id, an entry with inner whitespace, a bare `access:` — is ignored, and an
 * empty or unset value means no admins at all: the default denies.
 */
export function parseMcpAdmins(raw: unknown): string[] {
  if (typeof raw !== "string") return [];
  const entries: string[] = [];
  for (const part of raw.split(",")) {
    const entry = part.trim().toLowerCase();
    if (entry === "") continue;
    if (entry.startsWith("access:")) {
      const clientId = entry.slice("access:".length);
      if (clientId !== "" && !/\s/.test(clientId)) entries.push(entry);
      continue;
    }
    // A user JWT's identity is the email; the device id is `access:<email>`.
    if (/^[^@\s]+@[^@\s]+$/.test(entry)) entries.push(entry);
  }
  return entries;
}

/** Is this principal listed in `RELAY_MCP_ADMINS`? Empty list means nobody. */
export function isMcpAdmin(principal: Principal, admins: readonly string[]): boolean {
  if (admins.length === 0) return false;
  const clientId = principal.clientId.trim().toLowerCase();
  if (clientId === "") return false;
  // The same client id is `access:<client id>` in production and a second form
  // is the email itself; both are compared here so the entry means the
  // credential's client id, not the storage prefix of the device row.
  const forms = [`access:${clientId}`, clientId];
  return admins.some(
    (entry) => forms.includes(entry) || entry === principal.deviceId.trim().toLowerCase(),
  );
}

/** What an admin may reach beyond its own device. */
export interface ScopeOptions {
  /** A `RELAY_MCP_ADMINS` principal: every device, not just its own. */
  admin?: boolean;
  /** Every device id the store knows. Consulted only when `admin` is true. */
  allDeviceIds?: readonly string[];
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
  options: ScopeOptions = {},
): Allowed | Denied {
  const visible = options.admin
    ? [...new Set(options.allDeviceIds ?? [])]
    : visibleDeviceIds(principal);
  if (requested === undefined || requested === null || requested === "") {
    return { ok: true, deviceIds: visible };
  }
  if (typeof requested !== "string") {
    return {
      ok: false,
      status: 400,
      code: "invalid_device_id",
      message: "device_id must be a string.",
    };
  }
  // An admin may name any device; naming an unknown one yields an empty view
  // rather than a 404, the same way a device with no snapshot does.
  if (options.admin) return { ok: true, deviceIds: [requested] };
  if (!visible.includes(requested)) {
    return {
      ok: false,
      status: 403,
      code: "device_not_visible",
      message: "This device is not visible to the authenticated principal.",
    };
  }
  return { ok: true, deviceIds: [requested] };
}

/** Where a request is addressed: one device id, or the reason it is refused. */
export type SendTarget = { ok: true; deviceId: string } | Denied;

/**
 * `send_message`'s destination. A non-admin always addresses its own device — a
 * tool argument never rebinds the credential (design F10), which is why an
 * unknown `device_id` is ignored rather than refused. An admin may name any
 * device, and may omit it only when exactly one is registered: guessing between
 * several would deliver to the wrong bot.
 */
export function resolveSendTarget(input: {
  principal: Principal;
  admin: boolean;
  requested: unknown;
  knownDeviceIds: readonly string[];
}): SendTarget {
  const { principal, admin, requested } = input;
  if (!admin) return { ok: true, deviceId: principal.deviceId };

  if (requested !== undefined && requested !== null && requested !== "") {
    if (typeof requested !== "string") {
      return {
        ok: false,
        status: 400,
        code: "invalid_device_id",
        message: "device_id must be a string.",
      };
    }
    return { ok: true, deviceId: requested };
  }

  const known = [...new Set(input.knownDeviceIds)];
  if (known.length === 0) {
    return {
      ok: false,
      status: 400,
      code: "no_device",
      message: "No device is registered, so there is nothing to address.",
    };
  }
  if (known.length > 1) {
    return {
      ok: false,
      status: 400,
      code: "ambiguous_device",
      message: `device_id is required: ${known.length} devices are registered (${known.join(", ")}).`,
    };
  }
  return { ok: true, deviceId: known[0]! };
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
  /** A `RELAY_MCP_ADMINS` principal: the bot may belong to any device. */
  admin?: boolean;
}): ResolvedBot {
  const bot = input.bots.find((candidate) => candidate.bot_id === input.botId);
  if (!bot || (!input.admin && !canSeeBot(input.principal, bot))) {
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
