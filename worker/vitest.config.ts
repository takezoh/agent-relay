import { cloudflareTest } from "@cloudflare/vitest-plugin";
import { defineConfig } from "vitest/config";

/**
 * Tests run inside workerd (Miniflare) with the Worker, the Durable Object and
 * SQLite all real; nothing is deployed. See docs/design/verify-20261206-cloudflare-local.md
 * for why the plugin (not `@cloudflare/vitest-pool-workers`) is used here.
 *
 * The bindings below replace `[vars]` for tests only: the committed
 * `wrangler.toml` keeps `DEVICE_AUTH = "reject"` (fails closed), while tests
 * authenticate with the stub mode so each case does not have to mint a JWT.
 * The JWT path itself is exercised in test/auth-jwt.spec.ts against a mocked
 * JWKS endpoint.
 */
export default defineConfig({
  plugins: [
    cloudflareTest({
      wrangler: { configPath: "./wrangler.toml" },
      miniflare: {
        bindings: {
          DEVICE_AUTH: "stub",
          DEVICE_AUTH_STUB_CLIENT_ID: "test-client-id",
          DEVICE_AUTH_STUB_CLIENT_SECRET: "test-client-secret",
          ACCESS_TEAM_DOMAIN: "team.cloudflareaccess.com",
          ACCESS_AUD: "test-aud",
        },
      },
    }),
  ],
  test: {
    include: ["test/**/*.spec.ts"],
    // The router is a single Durable Object instance ("router") and the tests
    // reset its SQLite storage in beforeEach, so files must not run in
    // parallel against the same instance.
    fileParallelism: false,
  },
});
