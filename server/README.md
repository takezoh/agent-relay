# Relay server (Cloudflare Worker, router and Remote MCP device)

The Worker hosts the relay: the `MessageRouter` Durable Object, which keeps devices, Agents and inboxes, and the `RemoteMcpDevice` Durable Object, which carries MCP clients such as Muse as Agents. The contract between the router and its devices is `protocol/README.md`; this file covers the Worker itself.

**Deployment status.** Protocol v1 is live (the only revision). Deploy from this directory with the `cf` tool; the hostnames and origins come from the operator's local deploy config (`${LOCALAPPDATA}/AgentRelay/deploy
elay.json`):

```sh
npx cf deploy --mode handoffs-toolsmith
```

`cloudflare.config.ts` is the deployment configuration; `wrangler.toml` is the local test configuration. The retired `DeviceApproval` class is declared as a tombstone in `cloudflare.config.ts`, so the next deploy retires its namespace.

## Components

```text
src/
  edge/
    index.ts            fetch entry: route -> check settings -> authenticate -> hand to a Durable Object
    routing.ts          HTTP routing as a pure function
    auth/               Caller authentication, denied by default; device id from the credential
    config.ts           Settings and the cross-setting checks
    http-body.ts        Bounded request-body read
  contract/             Agents on Device (the leaf both router and devices import)
    device.ts           The Device interface
    frames.ts           Router-device frames: parsers, encoder, PROTOCOL_VERSION
    agent.ts            Agent addresses (<device_id>/<agent_id>)
    tools.ts            Tool definitions and declared-list checks
  router/               The center
    domain/             Pure rules and the primary test targets
      directory.ts      Reachability, staleness, refresh failures
      messaging.ts      Validation, idempotency, retention, cursors, the public message shape
      policy.ts         Who may call, send, see and acknowledge
      notify.ts         Which notify frames to send on store and on hello
      transfers.ts      Attachment capability rules
    ports/store.ts      StorePort and its row types (interfaces only)
    app/ops.ts          The operations, run against the StorePort
    client.ts           Router name, device/principal headers, principal type
    extensions.ts       Op extensions registered by a surface (Handoff)
    worker/
      durable-object.ts MessageRouter: the internal /ws endpoint, hello, call, notify, lazy maintenance
      store.ts          The SQL implementation of StorePort (relay_* tables)
      transfers.ts      Attachment transfer implementation
  devices/              Device implementations (what the router sees as a device)
    muse/               Muse device: descriptor, the Gmail notification port, runtime
    duet/               Duet device: descriptor and empty runtime
    dots/               Dots device: events, unread scan, alarm, runtime
    registry.ts         Device descriptors, runtimeFor(name, owner, ctx)
  mounts/mcp/           /<device>/mcp: MCP over HTTP with a device mounted
    host.ts             The Durable Object host, the Agent registry, the link to the router
    device.ts           DeviceRuntime / DeviceContext (the host-device boundary)
    agents.ts           Which MCP Agents are declared (idle rule)
  adapters/
    mcp/                JSON-RPC for MCP Streamable HTTP, tool results
  surfaces/
    handoff/            Private handoffs (not on the device contract); extension.ts registers its op
    transfers/http.ts   /cap/transfers
  shared/
    identity.ts         SUBJECT and the exclusive-audience check
test/                   Vitest on workerd, without deployment
env.d.ts                Env type. Secrets are optional so the Worker can start and deny requests without them.
```

## Routes

| Route | Caller | Authentication | Goes to |
|---|---|---|---|
| `GET /healthz` | anyone | none | the Worker |
| `GET /device/ws` (WebSocket) | a daemon | Access Service Token, audience `ACCESS_AUD_DEVICE` | `MessageRouter` `/ws`, with device id `ws:<client id>[:<host>]` |
| `POST /device/frames` | a device without a socket | same | `MessageRouter` `/inbound`, one `call` frame, same device id |
| `PUT`, `DELETE /device/tools` | a device without a socket | same | `MessageRouter` `/tools`: its tools, delivery target and target secret, same device id |
| `POST /muse/mcp` | Muse | `ACCESS_AUD_MUSE` | `cf:remote-mcp/muse` |
| `POST /duet/mcp` | Duet | `ACCESS_AUD_DUET` | `cf:duet/duet` |
| `POST /dots/mcp` | Dots | `ACCESS_AUD_DOTS` and `DOTS_ACCESS_SUBJECTS` | `cf:dots:<SHA-256 of verified subject>/dots` |

- Every device route is under `/device/`, which one Access application (path `/device/*`) protects. `X-Relay-Host` is folded into the device id on each of them, so a device keeps its id whether it holds a socket or speaks HTTP. The v1 path `/ws/device` was removed with protocol v1 and returns 404.
- `/mcp` alone returns 404 `agent_required`. An agent id is 1–63 characters of `[a-z0-9_-]`, starting with a letter or digit; anything else is `invalid_agent_path`.
- MCP is Streamable HTTP with JSON responses only: one JSON-RPC message per POST. Other methods return 405.
- The router's `/ws` is not routed from outside. The Worker entry reaches it after authenticating a daemon, and the Remote MCP device reaches it through the Durable Object binding. Either way the caller sets `x-relay-device`, and that is the only place a device id comes from.

## The router

One `MessageRouter` named `router` holds every device's WebSocket through the Hibernation API and stores:

| Table | Content |
|---|---|
| `relay_devices` | One row per device: name, platform, last seen, Agent list observation time, last refresh error |
| `relay_agents` | The Agents each device declared |
| `relay_messages` | Messages, with an `AUTOINCREMENT` `seq` that orders inboxes and cursors |
| `relay_read_positions` | One read position (`seq`) per recipient Agent |
| `relay_device_tools` | Each device's declared tool list, as JSON |

- `send_message` stores the message and sends `notify` to the recipient's device if it is connected: over its socket, or, for a Remote MCP device, as a wake-up of its object. That is delivery; nothing is queued or retried, and there is no alarm.
- After every `hello`, the router sends `notify` for each of the device's Agents that has a message the device has not notified yet.
- Before a send, the router asks a recipient device on a socket to re-read its Agents (`agents_refresh`) and waits up to `RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS`. `list_agents` does the same for every device on a socket.
- Maintenance runs lazily on incoming frames: devices past the grace period are removed, and up to 200 messages past the retention period are deleted per frame. Every read path applies the retention rule itself, so when deletion runs does not change what anyone sees.
- A `hello` with another protocol revision gets `error` (`protocol_mismatch`) and the socket is closed with 1002.
- Device tools: `hello` and `tools_snapshot` replace a device's stored tool list. `call_device_tool` sends one `tool_call` to the target device's newest socket and waits in memory for its `tool_result`: at most the call's `timeout_seconds`, at most 16 calls per device, and the call ends as `tool_outcome_unknown` if that socket closes. Only the target device can answer its call. Nothing about a call is stored. See "Device tools" in `protocol/README.md`.

## The Remote MCP device

Each device runs as its own `RemoteMcpDevice` host instance. Muse uses the object named `remote-mcp`, device id `cf:remote-mcp`; Duet and Dots use their own objects. The generic `/mcp/<agent>` route is retired: a client reaches a device only through its `/<device>/mcp` mount.

- An MCP Agent is registered on its first call and declared to the router. It stops being declared `RELAY_MCP_AGENT_IDLE_SECONDS` after its last call; its next call declares it again. Active Dots subscriptions keep their agent declared. Messages stay in the router until the retention period ends.
- The device holds no socket. Each tool call becomes one `call` frame posted to the router's internal `/inbound` over the Durable Object binding, and the router's frames come back in the answer. `last_call_at` is recorded before any await, and a call is sent only after the declaration before it was answered, so the router always sees the Agent declared before its call.
- A call waits `RELAY_MCP_CALL_TIMEOUT_SECONDS` for the router's answer; a `call_device_tool` waits its `timeout_seconds` plus 5 seconds instead.
- It declares no device tools and answers a `tool_call` with `unknown_tool`.
- An alarm every `RELAY_MCP_KEEPALIVE_SECONDS` says `hello` while Agents are declared, so the router sees the device within its grace and resends any notify it missed, and withdraws idle Agents. When none is left, the alarm stops.
- Between alarms the router wakes the object with the `notify` frame (`POST /notify` over the binding) when one of its Agents gets a message; the object sleeps otherwise. The router learns the object's name from the `x-relay-object` header on each frame the device posts.
- The router sends generic unread hints. Muse delivers every message by email, Dots can deliver an MCP Event, and Duet reads its inbox through the relay tools.

### Dedicated client configuration

The generic `/mcp/<agent>` route is retired: create one owner-only Access application and unique audience per `/<device>/mcp` URL. `ACCESS_AUD_MCP` is kept only as an optional exclusion audience. Point the Muse connector at `/muse/mcp`. The connector uses the existing agent address and inbox. `list_agents` returns the address to use when sending to any client.

- **Muse** delivers one email per unread message from the owner's sending address to the fixed Muse mailbox: the message id and the delivery text (`protocol/notice.json`). Nothing else is added, and the device never marks the message read. After Gmail accepts the mail the device calls `mark_notified`; a failed or ambiguous send stays unnotified and is retried, so a duplicate is possible and a lost notification is not. The message stays available through `get_message` until the Agent acknowledges it or the retention period ends, and the Agent can list its own unread inbox. See [Muse Gmail setup and acceptance](../docs/operations/muse-gmail.md).
- **Duet** supports all relay tools and has no outbound notification configuration.
- **Dots** uses Streamable HTTP and advertises `inbox.unread` through `events/list`. Each subscription watches the authenticated subject's own Dots inbox. Configure `DOTS_ACCESS_SUBJECTS` with the allowed verified JWT subjects. Remove a subject there to revoke its event delivery as well as access to the MCP route. The subscription grants up to 24 hours and supports refresh, signing-key rotation, and idempotent unsubscribe. Events carry only `{ "message_id": "msg_…" }`, with no replay cursor; the signature says the event came from the relay. Pending events persist and retry on transport failures, 408, 429, and 5xx, up to five total attempts. HTTP 410 also removes the subscription.

Dots requires a trusted HTTPS egress endpoint at `DOTS_EGRESS_URL` (the `/deliver` path). Build it with `go build ./server/dots-egress` from the repository root. Run it behind a trusted TLS terminator with a shared `DOTS_EGRESS_TOKEN` of at least 32 characters, the same exact `DOTS_CALLBACK_HOSTS` comma-separated list on both processes, and `DOTS_EGRESS_LISTEN` if the default loopback listener `127.0.0.1:8788` is unsuitable. Configure only callback hosts operated by the receiving service. The egress service resolves and checks public addresses for every request, connects to a checked address, verifies TLS using the callback hostname, and returns the callback status without following redirects. The Worker signs the callback body before passing it to egress. See the [OpenAI MCP Events reference](https://developers.openai.com/plugins/build/mcp-events).

The Worker rejects redirects from the egress endpoint. On a new subscription, the callback must echo the signed verification challenge. A successful `events/subscribe` result includes `id` and `refreshBefore`. See [Deploy the Dots egress service](../docs/operations/deploy-cloudflare.md#deploy-the-dots-egress-service) for HTTPS routing, Access configuration, and subscription checks.

Local verification uses `npm test` from `server/` and `go test ./...` from the root. It uses fake JWKS, email, and webhook services, plus a local TLS server for the egress path.

## Run and test locally

`@cloudflare/vitest-plugin` supplies workerd. The tests run without a Cloudflare account or deployment.

```sh
cd server
npm ci
npm test              # = vitest run
npm run typecheck     # = tsc --noEmit
npm run dev           # = wrangler dev --local (no deployment)
```

| Area | Tests |
|---|---|
| Pure router rules: addresses, reachability, validation, idempotency, retention, policy, notify | `test/router-core.spec.ts` |
| The operations against a fake store, including read positions | `test/router-ops.spec.ts` (`test/fake-store.ts`) |
| Device tools: list checks, call arguments and device answers (pure), and both ops against a fake store and a fake call hook | `test/device-tools-core.spec.ts`, `test/device-tools-ops.spec.ts` |
| Device tools on workerd: a test device declares tools and answers `tool_call`; results, refusals, a foreign answer, timeouts, a disconnect, the per-device limit, and a call from an MCP client | `test/device-tools.spec.ts` |
| The router Durable Object on workerd: hello, protocol mismatch, call, notify and resync, refresh, grace, retention | `test/router.spec.ts` |
| MCP Agent idle rules and the MCP JSON-RPC surface | `test/remote-mcp-core.spec.ts` |
| The Remote MCP Durable Object end to end: MCP calls, registration on first call, the idle rule, messages between an MCP Agent and a daemon Agent | `test/remote-mcp.spec.ts` |
| Frames against the protocol fixtures and version | `test/wire.spec.ts` |
| Authentication modes, Access JWT verification with a test JWKS, routing | `test/auth.spec.ts`, `test/auth-jwt.spec.ts`, `test/routing.spec.ts` |

`[vars]` in `wrangler.toml` sets `DEVICE_AUTH = "access-jwt"`. Tests override it with `DEVICE_AUTH=stub` and dummy credentials through `miniflare.bindings` in `vitest.config.ts`, and shorten `RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS` to 1. The files contain no live credentials.

## Authentication

- `DEVICE_AUTH` denies by default. `reject`, an unset value and unknown values all return 401.
- `DEVICE_AUTH=stub` compares `CF-Access-Client-Id` and `CF-Access-Client-Secret` against `DEVICE_AUTH_STUB_CLIENT_ID/SECRET` in constant time. Use it only for local testing.
- `DEVICE_AUTH=access-jwt` verifies `Cf-Access-Jwt-Assertion`. It fetches JWKS from `https://<team>.cloudflareaccess.com/cdn-cgi/access/certs`, verifies RS256, checks `iss` against the team domain, checks that `aud` includes the route's audience, and validates `exp` and `nbf` with 30 seconds of clock skew. The Worker refuses every request until `ACCESS_TEAM_DOMAIN` and `ACCESS_AUD_DEVICE` are set.
- On `/device/ws` the device id is `ws:<client id>`, plus `:<host>` from `X-Relay-Host` when present. The identity comes from the first available claim in this order: `common_name` (Service Token), `email`, `sub`.
- On `/<device>/mcp` the identity only admits the caller; the Agent is the device's declared Agent. Anyone admitted by that device's Access policy can act as that Agent, so each policy must admit only the owner.

## Settings and secrets

Nonsecret settings are in `[vars]` in `wrangler.toml`. All boundaries are inclusive.

| Name | Default | Meaning |
|---|---|---|
| `DEVICE_AUTH` | `reject` | `access-jwt` or `stub`. All other values deny access. |
| `RELAY_DEVICE_GRACE_SECONDS` | `600` | How long a device stays reachable after it was last seen, unless it holds a socket (`protocol/README.md`, Reachability) |
| `RELAY_MESSAGE_RETENTION_SECONDS` | `604800` | Messages are deleted this long after they were created, read or not |
| `RELAY_AGENTS_STALE_SECONDS` | `900` | How old a device's Agent list may be before `list_devices` calls that device stale |
| `RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS` | `5` | How long the router waits for a device's Agent re-read. A late answer is still stored. |
| `RELAY_MCP_AGENT_IDLE_SECONDS` | `604800` | An MCP Agent stops being declared this long after its last call |
| `RELAY_MCP_CALL_TIMEOUT_SECONDS` | `15` | How long one MCP call waits for the router |
| `RELAY_MCP_KEEPALIVE_SECONDS` | `120` | How often the Remote MCP device says `hello` to the router while it declares an Agent |

The Worker refuses every request with `invalid_configuration` when the retention period is shorter than the MCP idle period (an MCP client that reads its inbox once per idle period must never lose an unread message), or when the keepalive is not below the grace period.

Use `wrangler secret put` for the following.

| Name | Purpose |
|---|---|
| `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE` | Access JWT verification for the device route |
| `ACCESS_AUD_MCP`, `ACCESS_AUD_{MUSE,DUET,DOTS}` | Optional legacy exclusion audience and the per-device MCP audiences |
| `DEVICE_AUTH_STUB_CLIENT_ID`, `DEVICE_AUTH_STUB_CLIENT_SECRET` | Credentials used only for `stub` authentication |

## Observed pitfalls

1. **The bundled workerd limits `compatibility_date`.** The version bundled with `@cloudflare/vitest-plugin` supports up to `2026-08-22`. A newer date fails `npm test` with `newest date supported by this server binary is "2026-08-22"`, while `wrangler dev` can still start.
2. **`@cloudflare/vitest-pool-workers` was renamed to `@cloudflare/vitest-plugin`.** Pass `cloudflareTest()` as a Vite plugin. The old `defineWorkersConfig`, `test.poolOptions.workers` and `isolatedStorage` APIs are unavailable.
3. **`rowsWritten` returns 1 even for a skipped `INSERT OR IGNORE`.** Confirm an insert by reading the row back (as `insertMessage` in `src/router/store.ts` does) or with `RETURNING`.
4. **Version 1.10.3 lacks `fetchMock` in `cloudflare:test`.** Tests replace `globalThis.fetch` to return JWKS and restore it in `afterEach`.
5. **Storage is shared between tests.** Integration tests reset state in `beforeEach`, and `fileParallelism: false` keeps one file at a time on the shared Durable Objects.
6. **npm 11 restricts install scripts.** Tests still run if the `workerd` and `esbuild` postinstall scripts are unapproved.
7. **The entry module treats named exports as handlers.** If `src/index.ts` exports a plain value, `wrangler dev --local` fails with `Incorrect type for map entry …`. Vitest imports only the default handler and misses it. Export only handlers and Durable Object classes from the entry module.
8. **A Durable Object method named `connect` clashes with the base class.** The Remote MCP device's link method is `openLink`.
9. **Recreate local SQL state after changing a table shape.** `CREATE TABLE IF NOT EXISTS` does not migrate existing local state; delete `.wrangler/state` for a local run.

## Not in this implementation

- Deployment, Cloudflare resource creation, DNS and Service Token issuance.
- OAuth 2.1 for MCP clients. Each `/<device>/mcp` route relies on Cloudflare Access.
- SSE and server-initiated MCP notifications. A device reads its Agent's inbox after `notify`.
- CI execution. Tests ran locally.

Attachments are implemented: transfer tools are served on the device MCP surface, and `/cap/transfers` carries the capability-scoped chunks. See `docs/operations/binary-attachments.md`.

See [Private handoffs](HANDOFF.md) for the opt-in MCP tools, human pages, Access configuration, and local verification.

Device approvals are no longer served by this Worker; they live in the separate [Agent Auth](https://github.com/takezoh/agent-auth) service. This Worker keeps its own Access verification for `/handoff/read/*` only.
