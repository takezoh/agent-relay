/**
 * Device presence: the one rule that decides whether a device row is still a
 * device. Pure, so the boundary is tested without workerd. Every read path
 * (list_devices, list_bots, send_message) and the lazy deletion in the Durable
 * Object go through `isDeviceLive`; none of them may apply its own cut-off.
 *
 * A device is live while its socket is open, or for `graceSeconds` after it was
 * last seen (its last hello, socket close, or MCP call). Once the grace has
 * passed and it is offline, its row and its bot snapshot are deleted. A daemon
 * that connects again simply sends hello and is recorded anew.
 */

/** How long a disconnected device keeps its row (10 min). */
export const DEFAULT_DEVICE_GRACE_SECONDS = 600;

export interface PresenceFacts {
  /** Is a daemon socket open right now? An open socket is always live. */
  connected: boolean;
  /** RFC 3339 time the device was last seen (hello, socket close, MCP call). */
  lastSeen: string;
  /** RFC 3339 time of the decision. */
  now: string;
  graceSeconds: number;
}

/**
 * Live means connected now, or offline for no longer than the grace. The grace
 * is inclusive: a device offline for exactly `graceSeconds` is still live, one
 * millisecond later it is not. An unreadable `lastSeen` is not live.
 */
export function isDeviceLive(facts: PresenceFacts): boolean {
  if (facts.connected) return true;
  const elapsedMs = Date.parse(facts.now) - Date.parse(facts.lastSeen);
  if (Number.isNaN(elapsedMs)) return false;
  return elapsedMs <= facts.graceSeconds * 1000;
}

/** A row the sweep may delete: not connected and past the grace. */
export function expiredDeviceIds(
  devices: readonly { device_id: string; last_seen: string }[],
  isConnected: (deviceId: string) => boolean,
  now: string,
  graceSeconds: number,
): string[] {
  return devices
    .filter(
      (device) =>
        !isDeviceLive({
          connected: isConnected(device.device_id),
          lastSeen: device.last_seen,
          now,
          graceSeconds,
        }),
    )
    .map((device) => device.device_id);
}
