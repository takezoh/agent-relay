/**
 * The device directory: whether a device is reachable, and how fresh its Agent
 * list is. Pure, so every boundary is tested without workerd.
 *
 * Every read path (list_agents, send_message, the lazy sweep) goes through
 * `isReachable`; none of them applies its own cut-off. All devices are the same
 * kind: they hold a WebSocket to the router, so there is one grace period.
 */

/** How long a disconnected device stays reachable (10 min). */
export const DEFAULT_DEVICE_GRACE_SECONDS = 600;

export interface PresenceFacts {
  /** Is one of the device's sockets open right now? */
  connected: boolean;
  /** RFC 3339 time the device was last seen (hello, any frame, socket close). */
  lastSeen: string;
  /** RFC 3339 time of the decision. */
  now: string;
  graceSeconds: number;
}

/**
 * Reachable means connected now, or disconnected for no longer than the grace.
 * The grace is inclusive: a device offline for exactly `graceSeconds` is still
 * reachable, one millisecond later it is not. An unreadable time is not
 * reachable.
 */
export function isReachable(facts: PresenceFacts): boolean {
  if (facts.connected) return true;
  const elapsedMs = Date.parse(facts.now) - Date.parse(facts.lastSeen);
  if (Number.isNaN(elapsedMs)) return false;
  return elapsedMs <= facts.graceSeconds * 1000;
}

/** Until when a sender can still reach the device: null while it is connected. */
export function reachableUntil(facts: Omit<PresenceFacts, "now">): string | null {
  if (facts.connected) return null;
  const lastSeen = Date.parse(facts.lastSeen);
  if (Number.isNaN(lastSeen)) return null;
  return new Date(lastSeen + facts.graceSeconds * 1000).toISOString();
}

/** Devices the lazy sweep may delete: not connected and past the grace. */
export function unreachableDeviceIds(
  devices: readonly { device_id: string; last_seen: string }[],
  isConnected: (deviceId: string) => boolean,
  now: string,
  graceSeconds: number,
): string[] {
  return devices
    .filter(
      (device) =>
        !isReachable({
          connected: isConnected(device.device_id),
          lastSeen: device.last_seen,
          now,
          graceSeconds,
        }),
    )
    .map((device) => device.device_id);
}

/** Why an Agent list may be outdated. Empty means "trust it". */
export type StaleReason = "never_observed" | "offline" | "ttl_exceeded" | "refresh_failed";

/** How old an Agent list may be before it is reported stale (15 min). */
export const DEFAULT_AGENTS_STALE_SECONDS = 900;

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
  connected: boolean;
  now: string;
  staleSeconds: number;
  /** A failed re-read the router recorded, or one this call saw. */
  lastRefreshError: string | null;
}

/**
 * `stale` is "this list may not be the device's current Agents". It is true
 * when the device is offline, the list is older than the TTL, a re-read failed,
 * or nothing was ever observed. It is not the opposite of `connected`.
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

export function describeRefreshFailure(outcome: RefreshOutcome): string | null {
  if (outcome.ok) return null;
  const code = outcome.code ? outcome.code : "refresh_failed";
  return outcome.reason ? `${code}: ${outcome.reason}` : code;
}
