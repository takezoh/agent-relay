/**
 * What a device or surface needs from the router, without importing its
 * Durable Object implementation. The edge sets the principal header; the router
 * trusts it exactly as it trusts the device header (both only come from the
 * Worker entry).
 */

export const ROUTER_NAME = "router";
export const DEVICE_HEADER = "x-relay-device";
export const PRINCIPAL_HEADER = "x-relay-principal";
/**
 * Set by a device that is an object of this Worker (the Remote MCP device) on
 * each frame it hands in: its Durable Object name. The router wakes that object
 * with `POST NOTIFY_PATH` instead of a socket frame. Only callers inside the
 * Worker reach the router, and the edge never forwards this header.
 */
export const OBJECT_HEADER = "x-relay-object";
/** Where the router posts a `notify` frame, as the body, to such an object. */
export const NOTIFY_PATH = "/notify";

export type Principal = "human" | "machine";

export function principalFrom(headers: Headers): Principal {
  return headers.get(PRINCIPAL_HEADER) === "human" ? "human" : "machine";
}
