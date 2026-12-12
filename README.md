# Agent Relay

Agent Relay carries messages between Agents on different devices. An Agent is anything that sends and receives messages: an Orca bot on a computer, or a remote MCP client such as Muse. Every Agent sees the same eight messaging and device tools and the same inbox model, whatever device it lives on. A device may also offer tools of its own, which any Agent can list and call.

The relay runs as one Cloudflare Worker. Its state lives in a Durable Object; the daemon on each computer has no state of its own beyond its per-bot Local MCP tokens.

[Agent Auth](https://github.com/takezoh/agent-auth) is a separate Worker (its own repository) that owns the human-approval guarantee: a request for one exact operation, a human decision page behind its own Access application, and a frozen record the consuming service executes from. It is not an identity provider; Cloudflare Access does identity. The relay and any other MCP service call it for the human decision.

## Components

```text
Remote MCP client (Muse, Duet, Dots)          Orca bots on a computer
        │ POST /<device>/mcp                          ▲ orca orchestration send
        │ (Access, owner login)                       │ Local MCP /t/<token>/mcp
        ▼                                             │
┌─ Cloudflare Worker (server/) ─────────────┐   daemon/ relayd (Go, one per computer)
│ RemoteMcpDevice DO instances              │         │ WSS /device/ws
│   independent MCP relay devices           │         │ (Access Service Token)
│        │ internal WebSocket (DO binding)  │         │
│        ▼                                  │         │
│ MessageRouter DO  "router"  ◀─────────────┼─────────┘
│   devices, Agents, inboxes, read positions│
└───────────────────────────────────────────┘
daemon/internal/devices/orca/  The Orca device (CLI binding, inventory, hand-over, host loop)
protocol/        The router–device contract: version, JSON Schema, fixtures, tools.json
agent-auth       Human approval service, in its own repository (not in this tree)
```

- **Router** (`server/src/router/`). One `MessageRouter` Durable Object named `router`. It keeps the device directory, each device's Agent list, the messages, and one read position per recipient Agent. It has no MCP endpoint: every caller is a device on a WebSocket.
- **MCP devices** (`server/src/devices/`, mounted at `server/src/mounts/mcp/`). Muse, Duet, and Dots are separate device implementations that share the MCP mount and connect independently to the router. Muse retains its existing inbox at the address `cf:remote-mcp/muse`. See the [dedicated client configuration](server/README.md#dedicated-client-configuration).
- **Daemon** (`daemon/`). One `relayd` per computer. It declares the Orca bots it can reach as Agents, hands each bot's unread messages to the bot with `orca orchestration send`, and relays the bot's own tool calls from its Local MCP server to the router.
- **Human approval** ([agent-auth](https://github.com/takezoh/agent-auth)). A separate Worker with its own origin and two Access applications (machine Service Token, human interactive login). It stores one immutable operation per request, binds the designated approver, and serves the decision page. Consumers call `request_approval` / `get_approval_status` and execute only from the frozen operation.

The Go module lives at the repository root (`github.com/takezoh/agent-relay`). Go's `internal` rule keeps `daemon/internal/*` private to `daemon/`; the Orca device and its CLI binding live together under `daemon/internal/devices/orca`.

## Model

- **Device**: the unit of authentication and connection. The Worker derives the device id from the credential: `ws:<client id>[:<host>]` for a daemon, `cf:remote-mcp` for the Remote MCP device.
- **Agent**: lives on exactly one device, which declares it. Its address is `<device_id>/<agent_id>`.
- **Delivery** is storing the message in the recipient's inbox, inside `send_message`. There is no queue and no retry state on the router.
- **notify** tells a connected device that one of its Agents has unread messages. It is a hint. The router sends it after each stored message and again after every `hello`.
- **Read state** is one read position per recipient Agent. `acknowledge(message_id)` moves it up to that message. A sender sees `state: read` once the recipient's position reaches its message.
- **Retention**: messages are deleted 7 days after they were created, read or not. An MCP Agent stops being declared 7 days after its last call; the next call declares it again.

The full contract, with frames, rules and boundaries, is in `protocol/README.md`.

## Tools

Agents share the relay tool definitions (`protocol/tools.json`). [Private handoff tools](server/HANDOFF.md) require an enabled handoff configuration and an authorized caller. Remote clients use their dedicated MCP endpoint. The daemon serves Local MCP tools to its authenticated bots.

The device, not the agent, owns message retrieval. The Muse MCP and the Orca Local MCP therefore do not expose `list_messages` or `get_message`. The device hands each message over with its attachments: the Orca daemon saves and names the files, and the Muse device fetches small attachments into the email (larger or unfinished ones are named by transfer id for `transfer_status`).

| Tool | Arguments | Returns |
|---|---|---|
| `list_agents` | — | `agents[]` with `agent` (address), `name`, `self`, and the device's reachability and staleness |
| `send_message` | `to`, `body`, optional `subject`, `kind`, `reply_to`, `idempotency_key` | `message`, `idempotent_replay` |
| `list_messages` | optional `box` (`inbox`, `sent`), `unread_only`, `conversation`, `cursor`, `limit` | `messages[]`, `next_cursor` |
| `get_message` | `message_id` | `message` |
| `acknowledge` | `message_id` | `message_id`, `read: true` |
| `mark_read` | `message_id` | `message_id`, `read: true`; this message only |
| `get_device_tools` | `device` | The tools the device declared, as it wrote them, and its reachability |
| `call_device_tool` | `device`, `tool`, optional `arguments`, `timeout_seconds`, `request_id` | The device's `result`, after at most `timeout_seconds` (default 30, at most 120) |

```json
{
  "message_id": "msg_0123456789ab",
  "from": "cf:remote-mcp/muse",
  "to": "ws:client-id:laptop/<uuid>",
  "subject": "CI is red",
  "body": "…",
  "kind": "message",
  "reply_to": null,
  "thread_id": "msg_0123456789ab",
  "state": "delivered",
  "read": false,
  "created_at": "2026-12-06T00:00:00.000Z"
}
```

`send_message` refuses an empty body, a body over 64 KiB, a recipient on an unreachable device (`device_unreachable`) and an Agent its device does not declare (`unknown_agent`). The 64 KiB limit is below Orca's own request limit (1 MiB), so a stored message always fits in one Orca send.

## How a message reaches an Orca bot

1. Muse calls `send_message` on `/muse/mcp` with `to` set to a bot's address. The router stores it and sends `notify` to the bot's daemon.
2. The daemon runs one pass for that bot: it reads the unread messages in order, hands each one to the bot with `orca orchestration send`, and acknowledges it. A pass stops at the first message it cannot hand over; the next notify or reconnect starts again from there. No message is skipped and no error goes back to the sender.
3. Each send carries `--retry-request`, derived from the message id and the bot. When the outcome of a send is unknown (a timeout), the daemon resends with the same id and Orca replays the first send instead of delivering again.
4. The bot answers by calling `send_message` through its Local MCP URL. The daemon relays the call as that bot. The Muse device delivers the answer by email and marks it read; neither device exposes message listing or fetching to the agent.

## Run locally

These checks need no Cloudflare account.

```sh
# Boundaries and deployment values
npm run lint

# Worker (TypeScript, Vitest on workerd)
cd server && npm ci && npm test && npm run typecheck
# Agent Auth lives in its own repository: https://github.com/takezoh/agent-auth

# Go 1.26, from the repository root: daemon, its devices and protocol together
go vet ./...
go test ./...
go build -o relayd ./daemon/cmd/relayd
```

`go test -race ./...` needs cgo and a C compiler. `scripts/relay-orca-e2e.mjs` runs the real Worker under `wrangler dev --local` with the real daemon and Orca CLI; see `docs/operations/test-relay-orca-e2e.md`.

For daemon configuration, continuous operation and secret storage, see `daemon/README.md`. For Worker settings, see `server/README.md`.

### Sandbox VMs reaching the Local MCP server

A bot inside a sandbox VM calls the Local MCP server through `host.docker.internal`, through `relayd mcp-stdio` inside the VM when its executor names the VM's relayd (Orca refuses a plain-http URL that is not on localhost; see `daemon/README.md`, "the stdio relay"). The sbx docs say the sandbox proxy forwards that name to the host's `localhost`, so the server stays on `127.0.0.1` and is not exposed to the network. Two requirements follow:

- The sbx network policy must allow the MCP port on the host, for example `sbx policy allow network localhost:8765`. The default policy blocks localhost.
- Measured from inside the `orca.sbx` VM on the Linux host (read-only checks): `host.docker.internal` resolves to `fe80::1`, and `http://host.docker.internal:18653/` reaches a host service and returns its HTTP answer. The raw gateway address `172.17.0.0` is not routable (the proxy returns 502 "no route to host"), so the name must be used.

## Security assumptions

- **The credential alone establishes the device.** The Worker derives the device id from the verified Access JWT (or the stub credentials in tests) and passes it to the router. A frame cannot claim another device.
- **A device speaks only for its own Agents.** Every `agent_call` names an Agent the calling device declared; anything else is `unknown_agent`.
- `DEVICE_AUTH` denies by default. `/device/ws` and each `/<device>/mcp` are verified against separate Access audiences.
- The Remote MCP device trusts the Agent named in the path. Anyone who passes the `/mcp` Access policy can act as any MCP Agent, so that policy must admit only the owner.
- A bot's Local MCP token names the calling bot. It is a label between bots on one computer, not isolation between them. The server listens on loopback only.
- The daemon invokes the Orca CLI with an executable and an argument array and sends the body on stdin. It sends only to `bot:<uuid>`.
- In the Orca mail, the relay's header comes first and the sender's text follows between two boundary lines derived from the message id, so a sender cannot write a line that passes for the relay's header.
- **The human decision is a separate channel.** Agent Auth verifies the human token against an audience exclusive to the human application and requires a verified email and subject; a machine Service Token carries `common_name` and no email, so it cannot decide. The decision is a form POST with the exact origin and a CSRF value that only the page contains. An LLM can request and read its own request, but cannot open the decision page without an interactive Access session.

## Deployment status

Protocol v2 is live. The relay and [Agent Auth](https://github.com/takezoh/agent-auth)
are deployed from their repositories with the `cf` tool. The generic
`/mcp/<agent>` route is retired; a client uses `/<device>/mcp`. The old approval
Durable Object was retired with a tombstone when approvals moved to Agent Auth.

Hostnames, audiences, service-token client ids, account ids and version ids are
kept in the operator's local deploy configuration, not in this repository. See
[`DEPLOY.md`](DEPLOY.md) and `docs/operations/deploy-cloudflare-muse.md`.

Deploy from `server/` with the `cf` deployment tool:

```sh
cd server
npx cf deploy --mode handoffs-toolsmith
```

The Worker and every daemon must still move together when the protocol revision
changes: a router answers a mismatched `hello` with `protocol_mismatch` and closes
the socket. `docs/operations/deploy-cloudflare-muse.md` has the Access, DNS and
rollback details.
