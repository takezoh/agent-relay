/**
 * Who is calling, as the entry decided it.
 *
 * A principal is a property of the credential that opened the route, never of a
 * frame: `/device/*` is a Service Token (machine), `/mcp/<agent>` is the owner's
 * sign-in (human). The Remote MCP device is the only device the Worker creates
 * on the human route, so its id is the human marker.
 */

export type Principal = "human" | "machine";

/** The device id the Worker sets for the owner-login route. */
export const HUMAN_DEVICE_ID = "cf:remote-mcp";

export function principalOf(deviceId: string): Principal {
  return deviceId === HUMAN_DEVICE_ID ? "human" : "machine";
}
