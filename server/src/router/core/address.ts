/**
 * Agent addresses. Pure.
 *
 * An Agent always lives on one device, so its address is the pair
 * `(device_id, agent_id)`. Tools carry it as one string, `"<device_id>/<agent_id>"`.
 * The split is at the LAST `/`: a device id may contain `/` (it comes from an
 * identity the router does not control), an agent id never does.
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
