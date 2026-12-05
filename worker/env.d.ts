// Global ambient types for the Worker and for `cloudflare:test`'s `env`.
//
// Secrets are declared optional on purpose: the Worker must start (and refuse
// requests) with nothing configured. See README "デプロイ前に必要なもの".

interface BridgeEnv {
  readonly BRIDGE_ROUTER: DurableObjectNamespace;
  /** "access-jwt" | "stub" | anything else = reject. */
  readonly DEVICE_AUTH?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_ID?: string;
  readonly DEVICE_AUTH_STUB_CLIENT_SECRET?: string;
  /** <team>.cloudflareaccess.com (no scheme). */
  readonly ACCESS_TEAM_DOMAIN?: string;
  /** Cloudflare Access application audience tag. */
  readonly ACCESS_AUD?: string;
  readonly BRIDGE_TTL_SECONDS?: string;
  readonly BRIDGE_MAX_ATTEMPTS?: string;
  readonly BRIDGE_DISPATCH_BATCH?: string;
}

interface Env extends BridgeEnv {}

declare namespace Cloudflare {
  interface Env extends BridgeEnv {}
}
