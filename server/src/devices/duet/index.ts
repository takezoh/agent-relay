/**
 * The Duet fire port: one POST that starts the owner's scheduled task, which
 * tells Duet that its inbox has new messages. Pure: the runtime sends it.
 */

/** The API allows 30 fires per hour and task; this pace stays at 20. */
export const FIRE_INTERVAL_MS = 180_000;
const TIMEOUT_MS = 30_000;

/** When the next fire may go out. It outlives the object, so a restart keeps the pace. */
export const DUET_SCHEMA = [
  `CREATE TABLE IF NOT EXISTS duet_fire (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1), not_before INTEGER NOT NULL
  )`,
];

/** Null until both settings are present: Duet then has no delivery port. */
export function fireTarget(env: RelayEnv): { url: string; token: string } | null {
  const { DUET_FIRE_URL: url, DUET_FIRE_TOKEN: token } = env;
  return url && token ? { url, token } : null;
}

/** The text is the message ids, one per line, and nothing of the messages. */
export function fireRequest(target: { url: string; token: string }, messageIds: readonly string[]): Request {
  return new Request(target.url, {
    method: "POST",
    redirect: "manual",
    signal: AbortSignal.timeout(TIMEOUT_MS),
    headers: {
      authorization: `Bearer ${target.token}`,
      "anthropic-version": "2023-06-01",
      "content-type": "application/json",
    },
    body: JSON.stringify({ text: messageIds.join("\n") }),
  });
}

/** How long to hold after a refused fire: the pace, or Retry-After when that is longer. */
export function holdAfterFailure(retryAfter: string | null): number {
  const seconds = Number(retryAfter);
  return Number.isFinite(seconds) ? Math.max(FIRE_INTERVAL_MS, seconds * 1000) : FIRE_INTERVAL_MS;
}
