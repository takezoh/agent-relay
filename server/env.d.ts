// Global ambient types for the Worker and for `cloudflare:test`'s `env`.
//
// Secrets are declared optional on purpose: the Worker must start (and refuse
// requests) with nothing configured. See README "Predeployment checklist".

interface RelayEnv {
  readonly HANDOFFS?: DurableObjectNamespace;
  readonly HANDOFF_BUCKET?: R2Bucket;
  readonly HANDOFF_ENABLED?: string;
  readonly HANDOFF_ORIGIN?: string;
  readonly HANDOFF_LOCAL_AGENT?: string;
  readonly HANDOFF_TOOLSMITH_CLIENT_ID?: string;
  readonly HANDOFF_TOOLSMITH_AGENT?: string;
  readonly ACCESS_AUD_HUMAN?: string;
  readonly RELAY_BLOBS: R2Bucket;
  readonly RELAY_PUBLIC_ORIGIN: string;
  /** The MessageRouter Durable Object (one instance, "router"). */
  readonly RELAY_ROUTER: DurableObjectNamespace;
  /** The RemoteMcpDevice Durable Object (one instance, "remote-mcp"). */
  readonly REMOTE_MCP: DurableObjectNamespace;
  /** "access-jwt" | "stub" | anything else = reject. */
  readonly DEVICE_AUTH?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_ID?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_SECRET?: string;
  /** <team>.cloudflareaccess.com (no scheme). */
  readonly ACCESS_TEAM_DOMAIN?: string;
  /** AUD of the Access application guarding `/device/*` (Service Token). */
  readonly ACCESS_AUD_DEVICE?: string;
  /** AUD of the Access application guarding `/mcp` (owner login). */
  readonly ACCESS_AUD_MCP?: string;
  readonly ACCESS_AUD_MUSE?: string;
  readonly ACCESS_AUD_DUET?: string;
  readonly ACCESS_AUD_DOTS?: string;
  /** The scheduled task that tells Duet about new messages: its fire URL and token. */
  readonly DUET_FIRE_URL?: string;
  readonly DUET_FIRE_TOKEN?: string;
  readonly DOTS_ACCESS_SUBJECTS?: string;
  readonly DOTS_CALLBACK_HOSTS?: string;
  readonly DOTS_EGRESS_URL?: string;
  readonly DOTS_EGRESS_TOKEN?: string;
  /** The From/To lines of the Muse notice; configured per deployment. */
  readonly MUSE_NOTICE_FROM?: string;
  readonly MUSE_NOTICE_TO?: string;
  readonly MUSE_GMAIL_CLIENT_ID?: string;
  readonly MUSE_GMAIL_CLIENT_SECRET?: string;
  readonly MUSE_GMAIL_REFRESH_TOKEN?: string;
  /** How long a disconnected device stays reachable (default 600). */
  readonly RELAY_DEVICE_GRACE_SECONDS?: string;
  /** How long a message is kept after it was created (default 604800, 7 days). */
  readonly RELAY_MESSAGE_RETENTION_SECONDS?: string;
  /** How old an Agent list may be before list_devices calls it stale (default 900). */
  readonly RELAY_AGENTS_STALE_SECONDS?: string;
  /** How long the router waits for a device's Agent re-read (default 5). */
  readonly RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS?: string;
  /** Remote MCP: an MCP Agent stops being declared this long after its last call (default 604800). */
  readonly RELAY_MCP_AGENT_IDLE_SECONDS?: string;
  /** Remote MCP: how long one MCP call waits for the router (default 15). */
  readonly RELAY_MCP_CALL_TIMEOUT_SECONDS?: string;
  /** Remote MCP: how often it checks its router connection (default 120, below the grace). */
  readonly RELAY_MCP_KEEPALIVE_SECONDS?: string;
}

interface Env extends RelayEnv {}

declare namespace Cloudflare {
  interface Env extends RelayEnv {}
}
