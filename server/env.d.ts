// Global ambient types for the Worker and for `cloudflare:test`'s `env`.
//
// Secrets are declared optional on purpose: the Worker must start (and refuse
// requests) with nothing configured. See README "デプロイ前に必要なもの".

interface RelayEnv {
  readonly RELAY_ROUTER: DurableObjectNamespace;
  /** "access-jwt" | "stub" | anything else = reject. */
  readonly DEVICE_AUTH?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_ID?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_SECRET?: string;
  /** <team>.cloudflareaccess.com (no scheme). */
  readonly ACCESS_TEAM_DOMAIN?: string;
  /** Cloudflare Access application audience tag. */
  readonly ACCESS_AUD?: string;
  readonly RELAY_TTL_SECONDS?: string;
  readonly RELAY_MAX_ATTEMPTS?: string;
  readonly RELAY_ACK_TIMEOUT_SECONDS?: string;
  readonly RELAY_DISPATCH_BATCH?: string;
  readonly RELAY_BOTS_STALE_SECONDS?: string;
  readonly RELAY_BOTS_REFRESH_TIMEOUT_SECONDS?: string;
}

interface Env extends RelayEnv {}

declare namespace Cloudflare {
  interface Env extends RelayEnv {}
}
