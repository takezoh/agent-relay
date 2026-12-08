# Relay server (Cloudflare Worker and TypeScript MessageRouter)

The relay server receives requests from remote MCP clients and routes them to local Orca Bots. Muse is one such client. See `docs/design/design-20261206-muse-bridge.md` for the design and `docs/design/design-20261206-tech-selection.md` for the language choice.

**Deployed on 2026-12-06 with `DEVICE_AUTH = "access-jwt"`.** Use `https://<relay-host>` for new connections to the `agent-relay` Worker. The old host, `<relay-host>`, remains available until existing clients have migrated. On the old host, `/ws/device` uses Service Token authentication (Access `non_identity`) and `/mcp` uses user sign-in (Access `allow`). Before connecting to the new host, verify Access using §7 in `docs/operations/deploy-cloudflare-muse.md`. The Worker requires both audience settings and denies all requests if either is missing. Set `ACCESS_AUD_DEVICE` for `/ws/device` and `ACCESS_AUD_MCP` for `/mcp`. The Service Token has yet to be issued and a live test with a valid JWT remains pending. Deploy manually using the runbook. The scripts omit `wrangler deploy`.

## Components

```text
src/
  index.ts           fetch entry point: route, authenticate, then delegate to MessageRouter
  access-jwt.ts      Cloudflare Access JWT verification (JWKS / RS256 / iss / aud / exp)
  mcp.ts             JSON-RPC for MCP Streamable HTTP (initialize / tools/list / tools/call)
  tools.ts           Contracts and implementations for seven tools, including persistence before response
  durable-object.ts  MessageRouter: SQLite, WS Hibernation, dispatch, and alarms
  protocol.ts        Daemon ↔ Router frame types and boundary parser
  store.ts           SQL for messages, devices, and Bot snapshots
  limits.ts          List size limits
  core/              Pure functions and primary test targets
    state.ts         Allowed state transitions and rejection of invalid transitions
    messages.ts      Request and reply records, three ACKs, dispatch, expiration, and cursors
    idempotency.ts   Argument validation and idempotency key checks
    authorization.ts Principals, visibility, and destination resolution
    auth.ts          Device authentication, denied by default
    routing.ts       HTTP routing
test/                Vitest on workerd, without deployment
env.d.ts             Env type. Secrets are optional so the Worker can start and deny requests without them.
```

One Durable Object, `MessageRouter` named `router`, holds all devices, messages, and Bot snapshots.

## Tool contracts

`tools/list` returns seven tools. All argument schemas use `additionalProperties: false`.

| Tool | Arguments | Returns |
|---|---|---|
| `list_devices` | None | `devices[]` with `device_id`, `name`, `platform`, `connected_at`, `last_seen`, `connected`, `observed_at`, `stale`, `stale_reasons`, and `last_refresh_error` |
| `list_bots` | Optional `device_id` (`refresh` is accepted and ignored: connected devices are always re-read) | Requested `device_id` or null, `bots[]` with `device_id`, `bot_id` (Orca UUID), `name`, `specialty`, `paused`, `observed_at`, and `stale`, and `devices[]` in the same shape as `list_devices`. Paused Bots can receive messages. |
| `send_message` | Required `bot_id` and `body`, optional `subject`, `reply_to`, `idempotency_key`, and `bot_name` | `message`, `accepted: true`, and `idempotent_replay` |
| `list_messages` | Optional `direction`, `unread_only`, `conversation`, `cursor`, `bot_id`, and `limit` | `messages[]` in insertion order and `next_cursor` (null on the last page) |
| `get_message` | Required `message_id` | `message` |
| `get_message_status` | Required `message_id` | `message_id`, `state` (including `unknown`), `terminal`, `attempts`, `orca_message_id`, `has_reply`, `last_error`, `acks`, `updated_at`, and `expires_at` |
| `acknowledge` | Required `message_id` | `message_id` and `read: true`. Idempotent. |

Request example (`direction: "sent"`).

```json
{
  "message_id": "msg_0123456789ab",
  "device_id": "stub:client-id",
  "direction": "sent",
  "bot_id": "c915bfa1-c423-4deb-96f3-3552d45f0222",
  "bot_name": "Developer",
  "subject": "CI is red",
  "body": "…",
  "reply_to": null,
  "state": "queued",
  "attempts": 0,
  "orca_message_id": null,
  "acks": { "router_at": "2026-12-06T00:00:00.000Z", "daemon_at": null, "orca_at": null },
  "last_error": null,
  "created_at": "2026-12-06T00:00:00.000Z",
  "updated_at": "2026-12-06T00:00:00.000Z"
}
```

Reply example (`direction: "received"`).

```json
{
  "message_id": "msg_7f3a91c4d2e8",
  "device_id": "stub:client-id",
  "direction": "received",
  "reply_to": "msg_0123456789ab",
  "kind": "reply",
  "body": "LGTM",
  "read": false,
  "orca_message_id": "msg_5d74b9d681cb",
  "from_handle": "orca_session_id:aaa",
  "created_at": "2026-12-06T00:04:00.000Z",
  "updated_at": "2026-12-06T00:04:00.000Z"
}
```

Replies are independent messages linked to a request by `reply_to`. A request can receive multiple answers, progress updates, and errors. The request has no `reply` field. Each `list_messages` item returns only `message_id`, `direction`, `reply_to`, `kind`, `body`, `created_at`, and `read`. On requests, `kind` and `read` are null. Use `get_message_status` for delivery status.

See **Messages and replies** in `protocol/README.md` for the contract. A `cursor` is an opaque base64url string. Positions follow insertion order because `created_at` can be shared by messages created in the same millisecond. Invalid cursors return `invalid_cursor`.

Tool errors return an MCP result with `isError: true`. They use the following payload within the result.

```json
{ "error": { "code": "unknown_bot", "message": "…", "status": 404 } }
```

Common codes include `invalid_bot_id`, `empty_body`, `body_too_large`, `invalid_idempotency_key`, `unknown_bot` (404), `device_not_visible` (403), `idempotency_conflict` (409), `message_not_found` (404), `invalid_direction`, `invalid_unread_only`, `invalid_cursor`, `message_not_a_request` (409), `message_not_acknowledgeable` (409), `storage_error` (503), and `unknown_tool`.

### Persist before responding

`send_message` writes the SQL row before replying. If the write fails, it returns `storage_error` without accepting the message. The “persist before accept” tests in `test/lifecycle.spec.ts` use a SQL trigger to fail the INSERT on real workerd and check that no row or `accepted` response remains.

The Worker writes the row once, directly in `queued`. `accepted` describes the response. Writing `accepted` first and updating it to `queued` in a second write could strand the row if the Worker crashes between writes.

### Idempotency

A partial unique index enforces `idempotency_key` uniqueness per `(device_id, key)`. Reusing the same key with the same content returns the same `message_id` and `idempotent_replay: true`. Reusing it with different content returns 409 `idempotency_conflict` and preserves the original row.

Deduplication checks the returned row from `INSERT ... ON CONFLICT DO NOTHING RETURNING id`. See **Observed pitfalls** for why `rowsWritten` cannot determine the result.

## State transitions and three ACK stages

```text
accepted ──▶ queued ──▶ dispatching ──▶ delivered ──▶ reply_received
                  │            │  ▲          │
                  │            ▼  │(retryable nack)
                  └────────────┴──┴──────────┴──▶ unknown / failed / expired
```

- `queued` waits for dispatch. If the device is disconnected, the Worker sends on reconnection.
- `dispatching` means the Worker sent a `dispatch` frame and incremented `attempts`.
- `delivered` means the daemon returned the `orca orchestration send` receipt with Orca's `messageId`. The Bot has the message and may still be processing it (design F6).
- `reply_received` means the first reply arrived with a `requestId` matching the original `messageId` (design F4 and F9). Every reply is an independent `direction: "received"` message. Later replies leave the state as is.
- `unknown` means delivery is uncertain after an `unknown_outcome` NACK or after exhausting all attempts without an ACK. Automatic retries stop. A reply can move the state to `reply_received`.
- `failed` and `expired` reflect the attempt limit (default 5) or deadline (`expires_at`, TTL defaults to 24 hours and the alarm checks it). Both accept later replies as proof of delivery without resending the request.

`TRANSITIONS` allows `reply_received` from `dispatching`, `delivered`, `unknown`, `failed`, or `expired`. `accepted` and `queued` precede dispatch and cannot accept replies.

NACK `code` determines the transition, while `reason` is stored in `last_error`. See `protocol/README.md`.

| `code` | Transition |
|---|---|
| `unknown_outcome` | `unknown`, with no retry |
| `dispatch_expired` | `expired`, with no retry |
| Other codes, such as `in_flight`, `bot_not_found`, `cli_start_failed`, or an Orca error code | `queued` if attempts remain, otherwise `failed` |

The three ACK timestamps are `acks.router_at`, `acks.daemon_at`, and `acks.orca_at`.

| ACK | Meaning | State |
|---|---|---|
| Router receipt | The DO persisted the row and returned from `send_message`. | `queued` at response time |
| Daemon receipt | The daemon took the dispatch into its outbox (`{"type":"ack","stage":"daemon"}`). | Remains `dispatching` |
| Orca CLI receipt | `orca orchestration send` returned a `messageId` (`stage:"orca"`). | `delivered` |

Invalid transitions raise `MessageTransitionError` with `illegal_transition` or `unknown_state`. The daemon receives `{"type":"error","code":"illegal_transition"}`. Terminal states have no outgoing transitions. See `TRANSITIONS` in `src/core/state.ts`.

## Daemon–Worker frames

The table mirrors `protocol/README.md`, which defines the contract alongside the schemas and fixtures. Daemon types are in `daemon/internal/wire/frames.go`. The Worker parser is in `server/src/protocol.ts`.

| Frame | Sender | Fields | Meaning |
|---|---|---|---|
| `hello` | daemon → router | `type`, `protocol`, `device{client_id,name,platform,daemon_version}`, `bots[{bot_id,name}]` (optional `specialty` and `paused`. `list_bots` displays `paused` and it does not block delivery.), optional `observed_at` | Once per connection. Carries the version, Bot snapshot, and observation time. |
| `ack` `stage=daemon` | daemon → router | `type`, `stage`, `message_id` | The daemon received the dispatch and has yet to run the CLI. |
| `ack` `stage=orca` | daemon → router | `type`, `stage`, `message_id`, `orca_message_id` (optional duplicate value in `request_id`) | Orca CLI accepted the request and returned a `messageId`. The Bot has the message. |
| `nack` | daemon → router | `type`, `message_id`, `reason`, `code` | The attempt did not confirm delivery. |
| `reply` | daemon → router | `type`, `request_id`, `orca_message_id`, `body`, `from_handle`, optional `kind` (default `reply`) | A Bot reply. `request_id` identifies the original request, which can have multiple replies. |
| `ping` | daemon → router | `type` | The router returns `pong`. The current daemon uses WebSocket control pings. |
| `welcome` | router → daemon | `type`, `protocol`, `device_id`, `queued`, `bots` | Accepts `hello` and reports the number of waiting requests. |
| `dispatch` | router → daemon | `type`, `protocol`, `expires_at`, `message{message_id,bot_id,bot_name,subject,body,reply_to,created_at}`, `attempt` | Delivers one message. `attempt` starts at 1. The daemon starts no new attempt after `expires_at`. |
| `ack_recorded` | router → daemon | `type`, `stage`, `message_id`, `state` | State after applying an ACK or NACK. |
| `pong` | router → daemon | `type` | Response to `ping`. |
| `error` | router → daemon | `type`, `code`, `message` | The preceding frame could not be applied. |
| `bots_refresh` | router → daemon | `type` | Requests a new Bot snapshot. The daemon answers with `bots_snapshot` or `bots_refresh_failed`. |
| `bots_snapshot` | daemon → router | `type`, `observed_at`, `bots[{bot_id,name}]` (optional `specialty` and `paused`) | Replaces the device's snapshot. The router also accepts unsolicited snapshots. |
| `bots_refresh_failed` | daemon → router | `type`, `code`, `reason` | Records a failed refresh and keeps the existing snapshot as stale. |

An ACK requires `stage`. The daemon sends `daemon` on receipt, before running the CLI, and `orca` after the CLI returns a `messageId`. Both go on the same socket in that order. The Worker rejects ACKs without `stage` as `bad_frame`.

The daemon sends `hello` once per connection. Bot changes appear on reconnection and in response to `bots_refresh`, which `list_bots`, `list_devices` and `send_message` send to a connected device before they read its list. The daemon rereads `orca bot list --json` at each connection and reports its observation time in `observed_at`. A `hello` that omits that field leaves the stored list in place. See **Bot snapshot observation time** and **list_bots staleness and refresh** in `protocol/README.md`.

Device identity comes from the WebSocket tag or attachment, which derives from the authenticated credential. `hello.device` is self-reported and used for display.

## Run and test locally

`@cloudflare/vitest-plugin` supplies workerd. The tests run without a Cloudflare account or deployment.

```sh
cd server
npm install
npm test              # = vitest run (149 tests / 16 files)
npm run typecheck     # = tsc --noEmit
npm run dev           # = wrangler dev --local (no deployment)
```

The tests run a real Worker, Durable Object, SQLite, and WebSocket Hibernation in workerd.

| Requirement | Test |
|---|---|
| (a) Persist before returning `accepted` | `test/lifecycle.spec.ts` uses a SQL trigger to fail the INSERT and checks that no row or acceptance remains. |
| (b) Idempotent retries and 409 conflicts | `test/lifecycle.spec.ts`, `test/core-idempotency.spec.ts` |
| (c) Valid transitions and rejection of invalid ones | `test/core-state.spec.ts`, `test/core-messages.spec.ts`, and invalid ACKs in `test/lifecycle.spec.ts` |
| (d) Resume the connection and preserve state after hibernation | `test/hibernation.spec.ts` resumes the same socket after `evictDurableObject`. |
| (e) Authentication accepts and rejects | `test/core-auth.spec.ts` and `test/auth-jwt.spec.ts` verify real RS256 signatures against a test JWKS and check issuer, audience, expiry, and tampering. |
| (f) Per-device visibility | `test/visibility.spec.ts` exercises `list_bots`, `list_messages`, `get_message`, and `send_message` with two devices. |
| MCP admin visibility across devices, including destination resolution and replies | `test/admin.spec.ts`, `test/core-authorization.spec.ts` |
| (g) Return shape for all seven tools | `test/lifecycle.spec.ts`, `test/mcp.spec.ts` |
| Remote Inbox with separate replies, multiple replies per request, cursors, unread status, and acknowledgment | `test/inbox.spec.ts` |
| (h) Bot snapshot observation time, staleness, and refresh | `test/discovery.spec.ts`, `test/core-discovery.spec.ts` |
| (i) Device grace period and presence | `test/device-lifecycle.spec.ts`, `test/core-presence.spec.ts` |
| Alarm-driven retries and expiration | `test/recovery.spec.ts` covers NACK code classification, retries after ACK loss, stopping at `unknown`, and TTL. |

### Test configuration

`[vars]` in `wrangler.toml` keeps `DEVICE_AUTH = "reject"`. Tests override it with `DEVICE_AUTH=stub` and dummy client credentials using `miniflare.bindings` in `vitest.config.ts`. The files contain no live credentials. `test/auth-jwt.spec.ts` generates keys inside the test and replaces outbound fetch to return a JWKS with real RSA keys. It signs tokens using those keys.

## Authentication and authorization

- `DEVICE_AUTH` denies by default. `reject`, an unset value, and unknown values all return 401.
- `DEVICE_AUTH=stub` compares `CF-Access-Client-Id` and `CF-Access-Client-Secret` against `DEVICE_AUTH_STUB_CLIENT_ID/SECRET` in constant time. Use it only for local testing.
- `DEVICE_AUTH=access-jwt` verifies `Cf-Access-Jwt-Assertion`. It fetches JWKS from `https://<team>.cloudflareaccess.com/cdn-cgi/access/certs`, verifies RS256, checks `iss` against the team domain, checks that `aud` includes the route's audience, and validates `exp` and `nbf` with 30 seconds of clock skew. Configure `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE` for `/ws/device`, and `ACCESS_AUD_MCP` for `/mcp`. Identity comes from the first available claim in this order: `common_name` (Service Token), `email`, and `sub`. The verifier uses these settings directly.
- An authenticated principal ordinarily sees only its own device. A self-reported `device_id` in the body grants no access. An out-of-scope `device_id` argument returns 403 `device_not_visible`. Using a `bot_id` from another device returns 404 `unknown_bot` to avoid exposing the Bot's existence.
- `/mcp` supports admins and a permission limited to listing all devices with `list_devices`.

### MCP admins (`RELAY_MCP_ADMINS`)

A remote MCP client such as Muse uses a separate Service Token and therefore a different device identity from the daemon. Only designated admin principals can work across devices on `/mcp`.

- The Worker verifies the Access JWT for the `/mcp` audience, then checks the comma-separated allowlist. `email:<email>` uses case-insensitive ASCII comparison and `sub:<user-id>` uses exact comparison. `access:<clientId>` and bare `<clientId>` also work. An empty or unset value grants no admin access.
- Admin access on `/mcp` covers the following tools.
  - `list_devices` returns all devices with `connected` and `last_seen`.
  - `list_bots` returns Bots across devices and can filter by `device_id`.
  - `send_message` can target any `device_id`. If omitted, the Worker resolves the destination only when one device is registered. More than one returns 400 `ambiguous_device`. Zero returns 400 `no_device`.
  - `list_messages`, `get_message`, `get_message_status`, and `acknowledge` can access messages across devices without `device_id`. Pass a request ID as `conversation` to `list_messages` to filter replies.
- For non-admin principals, `send_message` ignores `device_id` and sends to the credential's device (design F10).
- `/ws/device` ignores `RELAY_MCP_ADMINS` so daemon credentials cannot broaden device permissions.

## Environment variables and secrets

The following nonsecret settings are in `[vars]` in `wrangler.toml`.

| Name | Default | Meaning |
|---|---|---|
| `DEVICE_AUTH` | `reject` | Supports `access-jwt` and `stub`. All other values deny access. |
| `RELAY_TTL_SECONDS` | `86400` | Lifetime before `expired` |
| `RELAY_MAX_ATTEMPTS` | `5` | Attempt limit for NACKs (`failed`) and ACK loss (`unknown`) |
| `RELAY_ACK_TIMEOUT_SECONDS` | `300` | Wait before requeuing a `dispatching` request without an ACK. Set longer than the daemon's send timeout. |
| `RELAY_DISPATCH_BATCH` | `20` | Maximum messages per dispatch batch |
| `RELAY_BOTS_STALE_SECONDS` | `900` | Age in seconds since `observed_at` before a Bot snapshot becomes `stale` |
| `RELAY_BOTS_REFRESH_TIMEOUT_SECONDS` | `5` | Maximum seconds a `list_bots`, `list_devices` or `send_message` call waits for a connected device's re-read. Late replies are still stored. |
| `RELAY_DEVICE_GRACE_SECONDS` | `600` | How long an offline device keeps its row and bot list before they are deleted. A connected device is never deleted. |

Use `wrangler secret put` for the following bindings.

| Name | Purpose |
|---|---|
| `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP` | Access JWT verification |
| `DEVICE_AUTH_STUB_CLIENT_ID`, `DEVICE_AUTH_STUB_CLIENT_SECRET` | Credentials used only for `stub` authentication |
| `RELAY_MCP_ADMINS` | Comma-separated Access JWT allowlist for cross-device access on `/mcp`. Empty or unset grants no admin access. |
| `RELAY_MCP_LIST_DEVICES_CLIENT_ID` | A matching verified Access JWT grants permission only to list all devices with `list_devices`. See the [Muse runbook](../docs/operations/deploy-cloudflare-muse.md#441-list-all-registered-devices-in-muse) to verify the ID. |

Use a separate audience for each route. `/ws/device` uses the Service Token app and `/mcp` uses the user sign-in app.

## Predeployment checklist

1. Choose a **Cloudflare account and plan**. Check free-tier limits and pricing for SQLite-backed DOs. Keep the account ID outside the repository and leave `account_id` in `wrangler.toml` commented out.
2. Create the self-hosted **Cloudflare Access application** and record its AUD and team domain.
3. Issue a **separate Service Token for each daemon device**. The token's `common_name` identifies that device. Keep the client ID and secret in the operating system's credential store.
4. Set `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, and `ACCESS_AUD_MCP` with `wrangler secret put`.
5. Set **`DEVICE_AUTH = "access-jwt"`** in `[vars]` in `wrangler.toml` for deployment.
6. Keep **`workers_dev = false`** in `wrangler.toml`. A `*.workers.dev` endpoint would be public and bypass Access. After deploying, verify in `wrangler deployments list` or the dashboard that there is no workers.dev URL.
7. Choose a **custom domain or route**. Leave the example `routes` commented out.
8. The first deploy applies the **Durable Object migration** (`v1`, `new_sqlite_classes`). If you already created the DO under another name, change the migration tag. A tag can be applied only once.
9. Configure the **Custom Connector** in the remote MCP client with the Remote MCP URL (`https://<host>/mcp`) and OAuth. Access connectivity, Service Token headers, and OAuth 2.1 with dynamic client registration still need verification (design V3) before production exposure.
10. Run the **daemon continuously** using systemd or Task Scheduler and prepare its Orca terminal handle. Run `orca orchestration check --terminal <handle>` from the terminal that holds the handle. Agent-session-bound processes receive `consumer_fencing`.

## Observed pitfalls

1. **The bundled workerd limits `compatibility_date`.** The version bundled with `@cloudflare/vitest-plugin` supports up to `2026-08-22`. Setting `2026-12-01` yields `newest date supported by this server binary is "2026-08-22"`. Top-level Wrangler bundles a newer workerd, so `wrangler dev` can start when `npm test` fails.
2. **`@cloudflare/vitest-pool-workers` was renamed to `@cloudflare/vitest-plugin`.** Version 0.23.0 is deprecated. Pass `cloudflareTest()` as a Vite plugin. The old `defineWorkersConfig`, `test.poolOptions.workers`, and `isolatedStorage` APIs are unavailable.
3. **`rowsWritten` returns 1 even for a skipped `INSERT OR IGNORE`.** Use the row returned by `ON CONFLICT DO NOTHING RETURNING id` to determine whether the insert occurred.
4. **Version 1.10.3 lacks `fetchMock` in `cloudflare:test`.** Tests replace `globalThis.fetch` to return JWKS. The Worker and tests run in the same isolate.
5. **Storage is shared between tests.** Integration tests call `reset()` in `beforeEach` and set `fileParallelism: false` in `vitest.config.ts`. One router DO serves the suite, so parallel resets interfere with other tests.
6. **npm 11 restricts install scripts.** Tests can still run if `workerd` and `esbuild` postinstall scripts are unapproved. `@cloudflare/workerd-linux-64` supplies the binary.
7. **Restore replaced fetch after tests.** A `fetchMock` equivalent leaks into other tests if you skip `deactivate()`. With the replacement in item 4, restore the original fetch in `afterEach`.
8. **The entry module treats named exports as handlers.** If `src/index.ts` exports values such as `VERSION`, `MAX_MCP_BODY_BYTES`, or `ROUTER_NAME`, `wrangler dev --local` fails with `Incorrect type for map entry '…': the provided value is not of type 'function or ExportedHandler'`. Vitest imports only the default handler and misses the error. Export handlers and Durable Object classes from the entry module and keep values as module-local `const` declarations.
9. **Recreate local SQL state after changing the `bots` or `messages` table shape.** This applied when `seen_at` moved to the snapshot-level `devices.bots_observed_at` and when `messages` added two directions and `read` (Step 8 batch 2b). `CREATE TABLE IF NOT EXISTS` does not migrate existing local state. At this stage there was no deployment or SQL migration, so recreate `.wrangler/state` for the local run.

## Design deviations and rationale

1. One `MessageRouter` DO replaces the prototype's one DO per device. `list_devices` and daemon connection management span devices. One authorization boundary is easier to verify. Query `device_id` and socket tags enforce device separation.
2. `send_message` writes directly to `queued` to avoid the crash window between two writes. `accepted` describes the response. Unit tests still cover the `accepted → queued` state transition.
3. Streamable HTTP returns JSON only. SSE is unavailable and `GET /mcp` returns 405. Add SSE if a real client needs it.
4. By default, `list_devices` returns only the authenticated principal's device. An account model that groups multiple devices under one remote principal is undecided. `visibleDeviceIds` in `src/core/authorization.ts` is the single place to change the visibility rule.
5. Access user tokens identify callers by `email` or `sub`. Both user tokens and Service Tokens are accepted while the client connection method (Service Token or OAuth) is undecided. Restrict the accepted methods once production requirements are set.

## Work outside this implementation

- Deployment, Cloudflare resource creation, DNS, and Service Token issuance.
- OAuth 2.1 metadata and dynamic client registration through `workers-oauth-provider`, pending confirmation of client capabilities.
- SSE and server-initiated wake-up notifications.
- Cross-account visibility and multi-device grouping.
- Bot-initiated notifications without `reply_to`. The Inbox receives only replies to existing requests. See `protocol/README.md`.
- SQL persistence across a `wrangler dev --local` process restart. This implementation tested DO SQL with `evictDurableObject` and `reset()`. See V2 for the separate process restart test.
- Live recovery after a socket drops before an ACK. The alarm requeues the `dispatching` row after `RELAY_ACK_TIMEOUT_SECONDS`, resends it, and sets `unknown` at `RELAY_MAX_ATTEMPTS`. Tests call the alarm directly.
- CI execution. Tests ran locally in this environment.
