/**
 * Bot snapshot freshness (discovery contract). Pure, so the rules can be
 * tested without workerd and both tools (`list_devices`, `list_bots`) go
 * through the same definition of `stale`.
 *
 * The snapshot is the daemon's `orca bot list --json` result. `observed_at` is
 * when the *daemon* read that list (its clock), and the router only refreshes
 * it on hello, on an explicit `bots_refresh`, and on reconnect
 * (protocol/README — periodic refresh is not implemented).
 */

/** Why a snapshot may be outdated. Empty means "trust it". */
export type StaleReason = "never_observed" | "offline" | "ttl_exceeded" | "refresh_failed";

/**
 * Keep a claim from the future from making a snapshot look fresh forever: a
 * daemon whose clock runs fast is clamped to the router's now.
 */
export function clampObservedAt(observedAt: string, now: string): string {
  return Date.parse(observedAt) > Date.parse(now) ? now : observedAt;
}

/** The outcome of one on-demand re-read, as list_bots saw it. */
export interface RefreshOutcome {
  ok: boolean;
  code?: string;
  reason?: string;
}

export interface SnapshotFacts {
  /** When the daemon said it read the list; null means never observed. */
  observedAt: string | null;
  /** Is a daemon socket open right now? */
  connected: boolean;
  now: string;
  /** How old a snapshot may be before it is called stale. */
  staleSeconds: number;
  /** A failed re-read that the router recorded, or that this call saw. */
  lastRefreshError: string | null;
}

export interface Staleness {
  /** True when any reason applies; a snapshot is only trusted when it is none. */
  stale: boolean;
  reasons: StaleReason[];
}

/**
 * `stale` is "this snapshot may not be the current bot list", and it is true
 * for any of: the device is offline, the snapshot is older than the TTL, a
 * re-read failed, or nothing was ever observed. It is **not** the opposite of
 * `connected`: a long-connected device whose snapshot is old is stale too, and
 * an offline device is never reported as fresh (that was C-3's failure mode).
 */
export function snapshotStaleness(facts: SnapshotFacts): Staleness {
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
