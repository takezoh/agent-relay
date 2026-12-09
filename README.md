# Agent Relay

Agent Relay lets any remote MCP client send requests to local Orca Bots and receive replies.
Muse is one example. The implementation works independently of the client.
See `docs/design/design-20261206-muse-bridge.md` for the design and live test record, kept under its original name.

**This repository has not been deployed.** No Cloudflare accounts, DNS records, Service Tokens, or resources were created. Wrangler was not installed.

## Components

```text
Remote MCP client
        │ Remote MCP (OAuth) + Service Token
        ▼
server/   Cloudflare Worker + Durable Object (SQLite)
   ├─ src/index.ts          Routing → device authentication → delegation to the DO
   ├─ src/mcp.ts            JSON-RPC (initialize / tools/list / tools/call)
   ├─ src/durable-object.ts One MessageRouter DO with a SQL schema, WS Hibernation, and alarms
   ├─ src/core/*            Pure functions (routing / state / auth / idempotency / messages)
   └─ test/                 Vitest on workerd, without deployment
        │ WSS (Cloudflare Access Service Token)
        ▼
daemon/   One Go binary per device, with no LLM
   ├─ cmd/relayd/           run / inventory / doctor
   ├─ internal/config/      Configuration and boundary validation. Keeps tokens out of output.
   ├─ internal/wss/         WSS client (reconnects, heartbeats, and expiration)
   ├─ internal/localmcp/    MCP server bound to 127.0.0.1 (send_message)
   ├─ internal/relay/       Daemon loop and ports (DeliveryPort / ReplyPort / TransportPort / StatePort / Clock)
   ├─ internal/dispatch/    State machine, file-backed outbox, reply recording, and deduplication
   ├─ internal/device/      Resolves bot:<UUID> again at delivery
   └─ internal/wire/        Frame types shared with the Worker under the protocol/ contract
adapters/orca/   OrcaCliAdapter for the daemon. Independent of daemon/internal.
protocol/        Language-independent Worker ↔ Daemon contract (JSON Schema / fixtures / version)
        ▼
Orca Runtime (source of truth for Bot inventory, reception, and execution)
```

The Go module lives at the repository root (`github.com/takezoh/agent-relay`). Go's `internal` import rules restrict `daemon/internal/*` to packages under `daemon/`. This keeps `adapters/orca` independent of the daemon's internal packages.

Register each device. The daemon discovers Bots dynamically from Orca and resolves them by UUID again at delivery. Bots use Orca's mailbox.

### Recommended configuration for continuous operation

```text
daemon ── send ──▶ Orca CLI (adapter resolves --on and sanitizes the environment) ──▶ Bot
   ▲                                                                                 │
   └──── send_message(reply_to=…) ── Local MCP tool (127.0.0.1, continuous operation) ◀┘
          Optional fallback: mailbox polling with orca orchestration check
```

- **Primary path.** At startup and each time it discovers Bots, the daemon uses `orca bot tools add` to register its Local MCP tool. The server name defaults to `agent_relay`. The Bot calls `send_message` with the `reply_to` supplied in the request. Registration is idempotent. The daemon treats `toolNameTaken` as success and logs a one-line warning on failure. The tool is available in Bot sessions that start after registration. The daemon records `via: mcp_tool`.
- **Fallback path.** The daemon polls the Orca mailbox with `orca orchestration check --peek` only if you set `AGENT_RELAY_ORCA_MAILBOX` or `--orca-mailbox`. The mailbox belongs to a terminal. Closing the terminal loses replies, so leave polling disabled for continuous operation. The daemon records `via: mailbox`.
- **Executors (optional).** Set `AGENT_RELAY_ORCA_TARGETS` (or `--orca-targets`) to a JSON file that names where the Orca CLI runs on this computer. Each executor is a chain of hops: an empty chain is this computer's Orca, and `{"kind": "sbx", "vm": …}` runs `sbx exec -i --no-progress <vm> orca …` inside a sandbox VM on this computer. Every computer runs one relayd that connects to the Relay directly; no executor crosses to another computer. See `docs/operations/orca-targets.example.json`. The daemon lists every executor's bots with `orca bot list --json`, sends each bot through the executor whose Orca holds it directly (never with `--on`), and registers the tool per executor: a local bot gets `http://127.0.0.1:<port>/t/<token>/mcp`, and a bot in a sandbox VM gets `http://host.docker.internal:<port>/t/<token>/mcp`. A bot that no executor holds directly is left out of the bot list and is shown by `relayd inventory --targets …` with the reason. Without the file, the daemon uses this computer's Orca only, as before.
- If identical reply bodies arrive on both paths, the daemon records a single reply.
- Disabling the mailbox is valid and does not trigger a warning. The daemon warns if it cannot register the tool.

One `MessageRouter` Durable Object named `router` stores all devices, messages, and Bot snapshots. See **Design deviations and rationale** in `server/README.md`.

## Tool contracts

`tools/list` returns seven tools. All argument schemas use `additionalProperties: false`.

| Tool | Arguments | Returns | Notes |
|---|---|---|---|
| `list_devices` | None | `devices[]` (`device_id`, `name`, `platform`, `connected_at`, `last_seen`, `connected`, `observed_at`, `stale`, `stale_reasons`, `last_refresh_error`) | Scoped to the calling device |
| `list_bots` | Optional `device_id` and `refresh` | `bots[]` (`device_id`, `bot_id` as an Orca UUID, `name`, `specialty`, `observed_at`, `stale`), `devices[]` | The daemon's `orca bot list --json` snapshot with its observation time. Use `refresh` to request a new snapshot. Waits up to 5 seconds. |
| `send_message` | Required `bot_id` and `body`, optional `subject`, `reply_to`, `idempotency_key`, and `bot_name` | `message` (see below), `accepted: true`, `idempotent_replay` | Persists before responding, equivalent to 202. Delivery is asynchronous. |
| `list_messages` | Optional `direction`, `unread_only`, `conversation`, `cursor`, `bot_id`, and `limit` | `messages[]` in insertion order and `next_cursor` | Defaults to the Remote Inbox (Bot to remote client). Use `direction: "sent"` to list your requests. The `read` field determines unread status. |
| `get_message` | `message_id` | `message` | IDs belonging to another device return 404 to avoid exposing existence. |
| `get_message_status` | `message_id` | `message_id`, `state`, `terminal`, `attempts`, `orca_message_id`, `has_reply`, `last_error`, `expires_at` | Requests only. Received messages return 409. |
| `acknowledge` | `message_id` | `message_id`, `read: true` | Marks a received message as processed. Idempotent. |

A `message` is either a request (`direction: "sent"`) or a reply (`direction: "received"`).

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
  "last_error": null,
  "created_at": "2026-12-06T00:00:00.000Z",
  "updated_at": "2026-12-06T00:00:00.000Z"
}
```

```json
{
  "message_id": "msg_7f3a91c4d2e8",
  "device_id": "stub:client-id",
  "direction": "received",
  "reply_to": "msg_0123456789ab",
  "kind": "reply",
  "body": "LGTM",
  "read": false,
  "created_at": "2026-12-06T00:04:00.000Z"
}
```

Each reply is a separate message with its own `message_id`. A request can receive any number of messages, including answers, progress updates, and errors. A reply's `reply_to` holds the request's `msg_...` ID.
The `idempotency_key` is unique per device and key. Retrying with the same key and content returns the **same message ID** with `idempotent_replay: true`. Reusing the key with different content returns 409 `idempotency_conflict` and preserves the original message.

## State transitions

```text
accepted ──▶ queued ──▶ dispatching ──▶ delivered ──▶ reply_received
    │           │            │  ▲            │
    │           │            ▼  │(retry)     │
    └───────────┴────────────┴──┴────────────┴──▶ failed / expired
```

- `accepted`. The Worker accepted and persisted the request before `send_message` returned.
- `queued`. The request is ready to deliver. It waits if the daemon is disconnected.
- `dispatching`. The Worker sent a `dispatch` frame and incremented `attempts`.
- `delivered`. The daemon acknowledged the `orca orchestration send` receipt containing Orca's `messageId`. The Bot has the request and may still be processing it. See design finding F6.
- `reply_received`. The first reply arrived with a `requestId` matching the original `messageId`. See design findings F4 and F9. Subsequent replies enter the Inbox as separate messages and leave the state unchanged.
- `failed` or `expired`. The request reached the attempt limit (default 5) or its TTL (default 24 hours, checked by alarm). Replies are still accepted.

Invalid transitions raise `MessageTransitionError` with `illegal_transition` or `unknown_state`. Terminal states have no outgoing transitions. `TRANSITIONS` in `server/src/core/state.ts` defines the transition rules.

## Run locally

These checks require no Cloudflare account or Wrangler CLI.

```sh
# Worker (TypeScript, Vitest)
cd server && npm test

# Go 1.26. Run from the module root to check daemon and adapters/orca together.
go vet ./... && go test ./... && go test -race ./...
go build -o relayd ./daemon/cmd/relayd
```

To inspect the daemon flow without a server, run a dry run.

```sh
./relayd run --dry-run --url ws://example.invalid/ws/device
# Build a hello frame. On dispatch, print the orca orchestration send argv to stderr.
```

`--dry-run` skips launching the CLI. For configuration, continuous operation, and secret storage, see `daemon/README.md`.

| Environment variable | Purpose |
|---|---|
| `AGENT_RELAY_WS_URL` | The Worker's `/ws/device` endpoint. Required. |
| `AGENT_RELAY_CLIENT_ID` / `AGENT_RELAY_CLIENT_SECRET` | Access Service Token. Sent in headers and excluded from logs. |
| `AGENT_RELAY_TOKEN_FILE` | Read the Service Token from a JSON file with mode 0600. Use this in place of the token environment variables. |
| `AGENT_RELAY_HOST_NAME` | Stable name of this computer (lower-cased; default: the OS host name). Sent as `X-Relay-Host`; the Worker keys the device by `<client id>:<host name>`, so daemons that share one Service Token stay separate. Changing it creates a new device. |
| `AGENT_RELAY_STATE_DIR` | Location of the outbox and loopback token |
| `AGENT_RELAY_SELF_BOT_ID` | UUID of the local Bot. The daemon adds `--chat new` only for a matching destination. See design finding F3. |
| `AGENT_RELAY_ORCA_FROM` | Orca handle passed to `--from` at delivery |
| `AGENT_RELAY_ORCA_MAILBOX` | Orca terminal handle to poll for fallback replies |
| `AGENT_RELAY_ORCA_TARGETS` | JSON file naming the Orca executors (local and `sbx` chains on this computer). Empty means this computer only. |
| `AGENT_RELAY_REPLY_POLL_MS` | Mailbox polling interval when polling is enabled. Defaults to 20000. |
| `AGENT_RELAY_MCP_ADDR` | Local MCP listen address. Loopback only. Defaults to `127.0.0.1:8765`. |

### Sandbox VMs reaching the Local MCP server

A bot inside a sandbox VM calls the Local MCP server through `host.docker.internal`. The sbx docs say the sandbox proxy forwards that name to the host's `localhost`, so the server stays on `127.0.0.1` and is not exposed to the network. Two requirements follow:

- The sbx network policy must allow the MCP port on the host, for example `sbx policy allow network localhost:8765`. The default policy blocks localhost.
- Measured from inside the `orca.sbx` VM on the Linux host (read-only checks): `host.docker.internal` resolves to `fe80::1`, and `http://host.docker.internal:18653/` reaches a host service and returns its HTTP answer. The raw gateway address `172.17.0.0` is not routable (the proxy returns 502 "no route to host"), so the name must be used.

| `ORCA_BIN` | Orca CLI executable. Defaults to `orca`. |

Set `AGENT_RELAY_MCP_TOOL_NAME` to change the MCP server name registered with Bots. It defaults to `agent_relay`.
For Worker settings, see `[vars]` in `server/wrangler.toml` and **Predeployment checklist** in `server/README.md`.

## Security assumptions verified in design Phase 0

- **The Service Token alone establishes device identity.** Message arguments and a claimed `--from` cannot grant access. Orca CLI accepts unverified `--from` values from a plain shell, as recorded in design finding F10.
- `DEVICE_AUTH` denies by default. The explicit `stub` mode is for local tests and also denies requests unless `DEVICE_AUTH_STUB_CLIENT_ID/SECRET` are configured. `access-jwt` denies requests until `setAccessJwtVerifier()` installs a verifier.
- The daemon invokes Orca CLI with an executable and argument array, and sends the body on stdin. It accepts only `bot:<uuid>` destinations.
- Local MCP listens on 127.0.0.1 and requires the loopback token generated at startup and stored with mode 0600.
- Without the `RELAY_ROUTER` DO binding, all endpoints except `/healthz` return 501 `router_unbound`.

## Before deploying to Cloudflare

1. Choose a **Cloudflare account and plan**. Check the free-tier limits for SQLite-backed Durable Objects. Keep the account ID outside the repository.
2. **Create the Durable Object** using `new_sqlite_classes` in migration `v1` of `wrangler.toml`. Installing Wrangler is a separate task.
3. Create a self-hosted **Cloudflare Access application** and issue a **Service Token**. Record the team domain and AUD.
4. Use `wrangler secret put` to set `DEVICE_AUTH_STUB_CLIENT_ID`, `DEVICE_AUTH_STUB_CLIENT_SECRET`, `ACCESS_AUD_DEVICE` for `/ws/device`, `ACCESS_AUD_MCP` for `/mcp`, and `ACCESS_TEAM_DOMAIN`.
5. Choose a **custom domain or route**. The `routes` in `wrangler.toml` are commented out.
6. Configure the **Custom Connector** in the remote MCP client with the Remote MCP URL (`https://<host>/mcp`) and OAuth. If the client cannot send Service Token headers, first choose how to satisfy the Access policy, such as Access for SaaS or a separate token scheme. This setup is unverified.
7. Run the **daemon continuously** using systemd or Task Scheduler. The primary Local MCP reply path runs without a terminal handle. Mailbox polling runs only with `--orca-mailbox`. Run `orca orchestration check --terminal <handle>` only from **the terminal holding that handle**. An agent-session-bound process receives `consumer_fenced`. Closing the terminal loses replies, so keep mailbox polling disabled for continuous operation.

## Work outside this implementation

- Deployment, resource creation, DNS configuration, and Service Token issuance were out of scope.
- `server/src/durable-object.ts` was not exercised under workerd because Wrangler was unavailable. The tests exercised the logic in `src/core/*` and `src/tools.ts`.
- Live OAuth and Connector configuration on the remote MCP client.
- Live daemon interoperability with a real Worker over WSS, Bot calls to `send_message`, and continuous operation on Windows. See **Remaining work and live verification** in `daemon/README.md`.
