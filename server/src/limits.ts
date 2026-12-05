/** Small shared limits; kept apart so core/ does not import the store. */

export const DEFAULT_LIST_LIMIT = 20;
export const MAX_LIST_LIMIT = 100;

/**
 * How old a bot snapshot may be before list_bots calls it stale (15 min).
 *
 * Orca bots are created, deleted and paused by a human, so they do not change
 * minute to minute. The router only re-observes on connect and on an explicit
 * refresh, so a much shorter TTL would make "connected but stale" the normal
 * state; 15 minutes still calls an abandoned snapshot stale inside a working
 * session.
 */
export const DEFAULT_BOTS_STALE_SECONDS = 900;

/**
 * How long list_bots waits for a re-read before answering `stale: true`
 * (5 s). `orca bot list --json` is one short-lived subprocess (normally well
 * under a second), and the daemon's own CLI timeout is `--send-timeout`
 * (120 s) — waiting for that would leave the MCP call hanging. A late answer is
 * still stored, so giving up on the wait loses nothing.
 */
export const DEFAULT_BOTS_REFRESH_TIMEOUT_SECONDS = 5;

export function clampLimit(limit: number | undefined): number {
  if (typeof limit !== "number" || !Number.isFinite(limit) || limit <= 0) {
    return DEFAULT_LIST_LIMIT;
  }
  return Math.min(Math.floor(limit), MAX_LIST_LIMIT);
}
