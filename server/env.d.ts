// Global ambient types for the Worker and for `cloudflare:test`'s `env`.
//
// Secrets are declared optional on purpose: the Worker must start (and refuse
// requests) with nothing configured. See README "Predeployment checklist".

interface RelayEnv {
  readonly RELAY_ROUTER: DurableObjectNamespace;
  /** "access-jwt" | "stub" | anything else = reject. */
  readonly DEVICE_AUTH?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_ID?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_SECRET?: string;
  /** <team>.cloudflareaccess.com (no scheme). */
  readonly ACCESS_TEAM_DOMAIN?: string;
  /** AUD of the Access application guarding `/ws/device` (Service Token). */
  readonly ACCESS_AUD_DEVICE?: string;
  /** AUD of the Access application guarding `/mcp` (owner login). */
  readonly ACCESS_AUD_MCP?: string;
  /**
   * Comma-separated MCP principals allowed to address every device:
   * `access:<service token client id>` or an email. Empty / unset means no
   * admins (the default). Only `/mcp` consults it; `/ws/device` never does.
   */
  readonly RELAY_MCP_ADMINS?: string;
  /** Comma-separated Access email:<email>, sub:<subject>, or exact clientId for list_devices. */
  readonly RELAY_MCP_LIST_DEVICES_CLIENT_ID?: string;
  readonly RELAY_TTL_SECONDS?: string;
  readonly RELAY_MAX_ATTEMPTS?: string;
  readonly RELAY_ACK_TIMEOUT_SECONDS?: string;
  readonly RELAY_DISPATCH_BATCH?: string;
  readonly RELAY_BOTS_STALE_SECONDS?: string;
  readonly RELAY_BOTS_REFRESH_TIMEOUT_SECONDS?: string;
  /** How long an offline device keeps its row and bot list (default 600). */
  readonly RELAY_DEVICE_GRACE_SECONDS?: string;
}

interface Env extends RelayEnv {}

declare namespace Cloudflare {
  interface Env extends RelayEnv {}
}
