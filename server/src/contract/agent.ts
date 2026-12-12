/**
 * Addresses. Pure.
 *
 * An Agent always lives on one device, so its address is the pair
 * `(device_id, agent_id)`. Tools carry it as one string, `"<device_id>/<agent_id>"`.
 * The split is at the LAST `/`: a device id may contain `/` (it comes from an
 * identity the router does not control), an agent id never does.
 *
 * A message may also come from the device itself, which is not an Agent: it has
 * no address beyond its device id and no inbox. A sender is therefore tagged,
 * and the tag — never the presence of an agent id — says which one it is.
 */

export interface AgentRef {
  device_id: string;
  agent_id: string;
}

export const MAX_AGENT_ID_LENGTH = 128;
export const MAX_DEVICE_ID_LENGTH = 256;

/** Printable ASCII without `/` (0x2f), 1-128 characters. */
const AGENT_ID_PATTERN = /^[\x21-\x2e\x30-\x7e]{1,128}$/;
/** Printable ASCII, 1-256 characters. */
const DEVICE_ID_PATTERN = /^[\x21-\x7e]{1,256}$/;

export function isAgentId(value: unknown): value is string {
  return typeof value === "string" && AGENT_ID_PATTERN.test(value);
}

export function isDeviceId(value: unknown): value is string {
  return typeof value === "string" && DEVICE_ID_PATTERN.test(value);
}

export function formatAgentRef(ref: AgentRef): string {
  return `${ref.device_id}/${ref.agent_id}`;
}

export function sameAgent(a: AgentRef, b: AgentRef): boolean {
  return a.device_id === b.device_id && a.agent_id === b.agent_id;
}

/** Parse `"<device_id>/<agent_id>"`, or null when it is not one. */
export function parseAgentRef(value: unknown): AgentRef | null {
  if (typeof value !== "string") return null;
  const slash = value.lastIndexOf("/");
  if (slash <= 0 || slash === value.length - 1) return null;
  const device_id = value.slice(0, slash);
  const agent_id = value.slice(slash + 1);
  if (!isDeviceId(device_id) || !isAgentId(agent_id)) return null;
  return { device_id, agent_id };
}

// ------------------------------------------------------------------ senders

/**
 * Who is calling on a device socket. The device id is not here: it comes from
 * the verified credential, never from a frame.
 */
export type CallSender = { kind: "agent"; agent_id: string } | { kind: "device" };

/**
 * Who sent a message: the device itself, or one of its Agents. The device id is
 * always present; an agent id only when an Agent sent it, and `kind` — not the
 * presence of `agent_id` — is what says which.
 */
export type Sender =
  | { kind: "agent"; device_id: string; agent_id: string }
  | { kind: "device"; device_id: string };

/** The sender a call on `deviceId` makes: an Agent it declared, or the device itself. */
export function senderFor(caller: CallSender, deviceId: string): Sender {
  if (caller.kind === "device") return { kind: "device", device_id: deviceId };
  return { kind: "agent", device_id: deviceId, agent_id: caller.agent_id };
}

/** The Agent an agent sender is; null for the device itself. */
export function agentOf(sender: Sender): AgentRef | null {
  if (sender.kind === "device") return null;
  return { device_id: sender.device_id, agent_id: sender.agent_id };
}

/** `"<device_id>/<agent_id>"` or `"<device_id>"`. For display; never parsed. */
export function formatSender(sender: Sender): string {
  return sender.kind === "agent" ? formatAgentRef(sender) : sender.device_id;
}

export function sameSender(a: Sender, b: Sender): boolean {
  if (a.kind === "device" || b.kind === "device") return a.kind === b.kind && a.device_id === b.device_id;
  return a.device_id === b.device_id && a.agent_id === b.agent_id;
}

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

/** Parse a `call` frame's sender. A kind it does not know is refused, never guessed. */
export function parseCallSender(value: unknown): CallSender | null {
  if (!isObject(value)) return null;
  if (value.kind === "device") return value.agent_id === undefined ? { kind: "device" } : null;
  if (value.kind !== "agent") return null;
  return isAgentId(value.agent_id) ? { kind: "agent", agent_id: value.agent_id } : null;
}

/** Parse a message's `from`: a tagged sender with its device id. */
export function parseSender(value: unknown): Sender | null {
  if (!isObject(value) || !isDeviceId(value.device_id)) return null;
  if (value.kind === "device") {
    return value.agent_id === undefined ? { kind: "device", device_id: value.device_id } : null;
  }
  if (value.kind !== "agent" || !isAgentId(value.agent_id)) return null;
  return { kind: "agent", device_id: value.device_id, agent_id: value.agent_id };
}
