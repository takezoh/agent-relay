/**
 * What a device or surface needs from the router, without importing its
 * Durable Object implementation. The edge sets the principal header; the router
 * trusts it exactly as it trusts the device header (both only come from the
 * Worker entry).
 */

export const ROUTER_NAME = "router";
export const DEVICE_HEADER = "x-relay-device";
export const PRINCIPAL_HEADER = "x-relay-principal";

export type Principal = "human" | "machine";

export function principalFrom(headers: Headers): Principal {
  return headers.get(PRINCIPAL_HEADER) === "human" ? "human" : "machine";
}
