/**
 * Settings for the router and the Remote MCP device, read from the Worker
 * environment. Pure: tests pass a plain object.
 *
 * One cross-setting rule is checked here: the message retention period must be
 * at least the Remote MCP Agent idle period. With that, an MCP client that reads
 * its inbox at least once per idle period never loses an unread message to the
 * retention deletion (design v6 §1.10). Both settings live in the same Worker,
 * so the check runs once, at the entry, and a violation fails closed.
 */

/** The router's default grace, staleness and retention. */
export const DEFAULT_DEVICE_GRACE_SECONDS = 600;
export const DEFAULT_AGENTS_STALE_SECONDS = 900;
export const DEFAULT_RETENTION_SECONDS = 7 * 24 * 60 * 60;

/** How long the router waits for a device's Agent re-read before answering stale. */
export const DEFAULT_AGENTS_REFRESH_TIMEOUT_SECONDS = 5;
/** A Remote MCP Agent stops being declared this long after its last call (7 days). */
export const DEFAULT_MCP_AGENT_IDLE_SECONDS = 7 * 24 * 60 * 60;
/** How long the Remote MCP device waits for the router's answer to one call. */
export const DEFAULT_MCP_CALL_TIMEOUT_SECONDS = 15;
/** How often the Remote MCP device checks in with the router (under the grace). */
export const DEFAULT_MCP_KEEPALIVE_SECONDS = 120;

export interface RelaySettings {
  deviceGraceSeconds: number;
  retentionSeconds: number;
  agentsStaleSeconds: number;
  agentsRefreshTimeoutSeconds: number;
  mcpAgentIdleSeconds: number;
  mcpCallTimeoutSeconds: number;
  mcpKeepaliveSeconds: number;
}

export type SettingsEnv = Partial<
  Record<
    | "RELAY_DEVICE_GRACE_SECONDS"
    | "RELAY_MESSAGE_RETENTION_SECONDS"
    | "RELAY_AGENTS_STALE_SECONDS"
    | "RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS"
    | "RELAY_MCP_AGENT_IDLE_SECONDS"
    | "RELAY_MCP_CALL_TIMEOUT_SECONDS"
    | "RELAY_MCP_KEEPALIVE_SECONDS",
    string | undefined
  >
>;

function positive(raw: string | undefined, fallback: number): number {
  const value = Number(raw);
  return raw !== undefined && raw !== "" && Number.isFinite(value) && value > 0 ? value : fallback;
}

function nonNegative(raw: string | undefined, fallback: number): number {
  const value = Number(raw);
  return raw !== undefined && raw !== "" && Number.isFinite(value) && value >= 0 ? value : fallback;
}

export function readSettings(env: SettingsEnv): RelaySettings {
  return {
    deviceGraceSeconds: nonNegative(env.RELAY_DEVICE_GRACE_SECONDS, DEFAULT_DEVICE_GRACE_SECONDS),
    retentionSeconds: positive(env.RELAY_MESSAGE_RETENTION_SECONDS, DEFAULT_RETENTION_SECONDS),
    agentsStaleSeconds: positive(env.RELAY_AGENTS_STALE_SECONDS, DEFAULT_AGENTS_STALE_SECONDS),
    agentsRefreshTimeoutSeconds: positive(
      env.RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS,
      DEFAULT_AGENTS_REFRESH_TIMEOUT_SECONDS,
    ),
    mcpAgentIdleSeconds: positive(env.RELAY_MCP_AGENT_IDLE_SECONDS, DEFAULT_MCP_AGENT_IDLE_SECONDS),
    mcpCallTimeoutSeconds: positive(env.RELAY_MCP_CALL_TIMEOUT_SECONDS, DEFAULT_MCP_CALL_TIMEOUT_SECONDS),
    mcpKeepaliveSeconds: positive(env.RELAY_MCP_KEEPALIVE_SECONDS, DEFAULT_MCP_KEEPALIVE_SECONDS),
  };
}

/** The cross-setting rules. An empty list means the settings are usable. */
export function settingsProblems(settings: RelaySettings): string[] {
  const problems: string[] = [];
  if (settings.retentionSeconds < settings.mcpAgentIdleSeconds) {
    problems.push(
      `RELAY_MESSAGE_RETENTION_SECONDS (${settings.retentionSeconds}) must be at least RELAY_MCP_AGENT_IDLE_SECONDS (${settings.mcpAgentIdleSeconds}); otherwise unread messages can be deleted while their recipient is still declared.`,
    );
  }
  // A device without a socket is reachable only within the grace after it
  // checks in, so a grace of 0 is refused too.
  if (settings.mcpKeepaliveSeconds >= settings.deviceGraceSeconds) {
    problems.push(
      `RELAY_MCP_KEEPALIVE_SECONDS (${settings.mcpKeepaliveSeconds}) must be below RELAY_DEVICE_GRACE_SECONDS (${settings.deviceGraceSeconds}); otherwise the Remote MCP device can drop out between check-ins.`,
    );
  }
  return problems;
}
