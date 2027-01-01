/**
 * The device directory: whether a device is reachable, and how fresh its Agent
 * list is. Pure, so every boundary is tested without workerd.
 *
 * Every read path (list_agents, send_message, the lazy sweep) goes through
 * `presence`; none of them applies its own cut-off. A device reaches the router
 * in one of two ways: it holds a WebSocket (the daemon), or it is routed, so the
 * router reaches it without one (an HTTPS target, or an object in this Worker)
 * and the device checks in by itself. Both share one grace period.
 */

export interface PresenceFacts {
  /** Is one of the device's sockets open right now? */
  socket: boolean;
  /** Does the router reach the device without a socket (a declared route)? */
  routed: boolean;
  /** RFC 3339 time the device was last seen (hello, any frame, socket close, route declaration). */
  lastSeen: string;
  /** RFC 3339 time of the decision. */
  now: string;
  graceSeconds: number;
}

/**
 * - `connected`: a tool call or a notify reaches the device now.
 * - `away`: the device lost its socket within the grace; messages to it are
 *   stored and wait for its next hello.
 * - `gone`: past the grace. Sends are refused and the sweep deletes it.
 *
 * A routed device has no `away`: seen within the grace it is reachable now,
 * past it it is gone. The grace is inclusive: seen exactly `graceSeconds` ago is
 * still within it, one millisecond later it is not. An unreadable time is gone.
 */
export type Presence = "connected" | "away" | "gone";

export function presence(facts: PresenceFacts): Presence {
  if (facts.socket) return "connected";
  const elapsedMs = Date.parse(facts.now) - Date.parse(facts.lastSeen);
  if (Number.isNaN(elapsedMs) || elapsedMs > facts.graceSeconds * 1000) return "gone";
  return facts.routed ? "connected" : "away";
}

/**
 * Until when the device stays reachable if it is not seen again: null while it
 * holds a socket, the end of the grace otherwise.
 */
export function reachableUntil(facts: Omit<PresenceFacts, "now" | "routed">): string | null {
  if (facts.socket) return null;
  const lastSeen = Date.parse(facts.lastSeen);
  if (Number.isNaN(lastSeen)) return null;
  return new Date(lastSeen + facts.graceSeconds * 1000).toISOString();
}

/** Devices the lazy sweep may delete: gone. A route does not keep a device. */
export function unreachableDeviceIds(
  devices: readonly { device_id: string; last_seen: string }[],
  hasSocket: (deviceId: string) => boolean,
  now: string,
  graceSeconds: number,
): string[] {
  return devices
    .filter(
      (device) =>
        presence({
          socket: hasSocket(device.device_id),
          routed: false,
          lastSeen: device.last_seen,
          now,
          graceSeconds,
        }) === "gone",
    )
    .map((device) => device.device_id);
}

/** Why an Agent list may be outdated. Empty means "trust it". */
export type StaleReason = "never_observed" | "offline" | "ttl_exceeded" | "refresh_failed";

/**
 * Keep a claim from the future from making a list look fresh forever: a device
 * whose clock runs fast is clamped to the router's now.
 */
export function clampObservedAt(observedAt: string, now: string): string {
  return Date.parse(observedAt) > Date.parse(now) ? now : observedAt;
}

/** The outcome of one on-demand re-read of a device's Agent list. */
export interface RefreshOutcome {
  ok: boolean;
  code?: string;
  reason?: string;
}

export interface SnapshotFacts {
  /** When the device said it read its Agent list; null means never. */
  observedAt: string | null;
  /** Presence is `connected` (see `presence`). */
  connected: boolean;
  now: string;
  staleSeconds: number;
  /** A failed re-read the router recorded, or one this call saw. */
  lastRefreshError: string | null;
}

/**
 * `stale` is "this list may not be the device's current Agents". It is true
 * when the device is not connected (`offline`), the list is older than the
 * TTL, a re-read failed, or nothing was ever observed. It is not the opposite of `connected`.
 */
export function snapshotStaleness(facts: SnapshotFacts): { stale: boolean; reasons: StaleReason[] } {
  const reasons: StaleReason[] = [];
  if (facts.observedAt === null) {
    reasons.push("never_observed");
  } else if (Date.parse(facts.now) - Date.parse(facts.observedAt) > facts.staleSeconds * 1000) {
    reasons.push("ttl_exceeded");
  }
  if (!facts.connected) reasons.push("offline");
  if (facts.lastRefreshError !== null) reasons.push("refresh_failed");
  return { stale: reasons.length > 0, reasons };
}
