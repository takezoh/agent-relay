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
