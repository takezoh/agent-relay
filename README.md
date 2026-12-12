# Agent Relay

Agent Relay carries messages between Agents on different devices. An Agent is declared by a device: an Orca bot on a computer, or a remote MCP client such as Muse. The relay defines one operation set in `protocol/tools.json`; each device exposes the subset its Agents need. The inbox is common. For the devices that deliver messages, the device owns retrieval: the Orca daemon hands each message and its saved attachments to the bot, and the Muse device delivers the message by email with small attachments included.

The relay runs as one Cloudflare Worker. `MessageRouter` and `RemoteMcpDevice` are Durable Objects; the Handoff surface has its own object; attachment bytes live in R2. The daemon keeps a state directory: Local MCP tokens, the thread-to-chat mapping, and saved attachments.

[Agent Auth](https://github.com/takezoh/agent-auth) is a separate Worker and repository for human approval. It is not an identity provider; Cloudflare Access does identity. The relay does not call Agent Auth today. It is available to devices and consumers that need one exact human decision over a frozen operation.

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
│   devices, Agents, inboxes, read state    │
│   attachment metadata; bytes in R2        │
└───────────────────────────────────────────┘
```

- **Router** (`server/src/router/`). One `MessageRouter` Durable Object named `router`. It keeps the device directory, each device's Agent list, the messages, and read state. It has no public MCP endpoint: every caller is a device on a WebSocket.
- **MCP devices** (`server/src/devices/`, mounted at `server/src/mounts/mcp/`). Muse, Duet, and Dots are separate device implementations that share the MCP mount and connect independently to the router. Muse retains its existing inbox at the address `cf:remote-mcp/muse`. See the [dedicated client configuration](server/README.md#dedicated-client-configuration).
- **Daemon** (`daemon/`). One `relayd` per computer. It declares the Orca bots it can reach as Agents, hands each bot's unread messages to the bot with `orca orchestration send`, and relays the bot's own tool calls from its Local MCP server to the router.
- **Attachments and handoff surfaces** (`server/src/surfaces/`). `/cap/transfers/...` serves capability-scoped uploads and downloads. Handoff is an opt-in surface, not part of the device contract.
- **Human approval** ([agent-auth](https://github.com/takezoh/agent-auth)). A separate service with its own origin and two Access applications (machine Service Token, human interactive login). It stores one immutable operation per request, binds the designated approver, and serves the decision page. Consumers call `request_approval` / `get_approval_status` and execute only from the frozen operation. The relay is not a consumer today.

The Go module lives at the repository root (`github.com/takezoh/agent-relay`). Go's `internal` rule keeps `daemon/internal/*` private to `daemon/`.

```text
server/src/
  contract/      The Agents-on-Device contract shared by router and devices
  router/        MessageRouter, domain rules, store, transfers
  devices/       Muse, Duet, Dots runtimes
  mounts/mcp/    /<device>/mcp host and the host-device boundary
  adapters/      MCP JSON-RPC framing and tool results
  surfaces/      Handoff and /cap/transfers
  edge/          Worker entry, routes, authentication, settings
  shared/        Identity and settings helpers
daemon/internal/
  contract/      The Go side of the device contract
  transport/     The WSS connection
  devices/orca/  Orca agents, hand-off, and host loop
protocol/        Frames, JSON Schema, fixtures, tools.json
```

## Model

- **Device**: the unit of authentication and connection. The Worker derives the device id from the credential: `ws:<client id>[:<host>]` for a daemon, `cf:remote-mcp` for Muse, `cf:duet` for Duet, and `cf:dots:<subject hash>` for Dots.
- **Agent**: lives on exactly one device, which declares it. Its address is `<device_id>/<agent_id>`.
- **Delivery** is storing the message in the recipient's inbox, inside `send_message`. There is no queue and no retry state on the router.
- **notify** tells a connected device that one of its Agents has unread messages. It is a hint. The router sends it after each stored message and again after every `hello`.
- **Read state** is the recipient's cumulative read position plus per-message receipts. `acknowledge(message_id)` advances the position to that message; it and every earlier message are read. `mark_read(message_id)` marks only that message, leaving earlier messages unread. A sender sees `state: read` when either applies. The Orca daemon acknowledges after hand-over; the Muse device marks each delivered message read.
- **Retention**: messages are deleted 7 days after they were created, read or not. An MCP Agent stops being declared 7 days after its last call; the next call declares it again. An upload that never completes is closed at its deadline; attachment bytes are removed when the transfer closes or the message is acknowledged.

The full contract, with frames, rules and boundaries, is in `protocol/README.md`.

## Tools

`protocol/tools.json` is the operation set. A device exposes a subset to its Agents (`allowedOps`); `tools/list` is authoritative. The relay does not force one identical surface on every device.

| Operation | Muse MCP | Orca Local MCP |
|---|---|---|
| `list_agents`, `send_message`, `get_device_tools`, `call_device_tool` | yes | yes |
| `list_messages`, `get_message` | no | no, the daemon reads internally |
| `acknowledge`, `mark_read` | no | yes |
| `begin_transfer`, `transfer_status`, `complete_transfer`, `abort_transfer` | yes | yes |
| `allocate_handoff`, `get_handoff_status` | conditional | conditional |

The device filters the operation set; the table is not a promise for Dots or Duet. The handoff tools require an enabled handoff configuration and an authorized caller. [Private handoff tools](server/HANDOFF.md) are described separately.

`send_message` takes `to`, `body`, optional `subject`, `kind`, `reply_to`, `attachments`, and `idempotency_key`. `attachments` is an array of at most ten distinct transfer IDs.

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
  "created_at": "2026-12-06T00:00:00.000Z",
  "attachments": [
    {
      "transfer_id": "tr_0123456789abcdef0123456789abcdef",
      "name": "report.txt",
      "mime": "text/plain",
      "size": 123,
      "state": "complete"
    }
  ]
}
```

`send_message` refuses an empty body, a body over 64 KiB, a recipient on an unreachable device (`device_unreachable`), an Agent its device does not declare (`unknown_agent`), and an attachment that is closed or already attached to another message (`attachment_unavailable`). The 64 KiB limit is below Orca's own request limit (1 MiB), so a stored message always fits in one Orca send.

## Attachments

A transfer is created before the message:

1. `begin_transfer` creates a transfer in `uploading` state and returns chunk descriptors.
2. The sender uploads chunks with the capability, then calls `complete_transfer`.
3. `send_message` accepts `uploading` or `complete` transfers. It stores the message and sends `notify` immediately; it does not wait for the upload.
4. The recipient's device sees `attachments[]` refs. `transfer_status` returns the completed chunks and a download descriptor; a missing chunk is not downloadable yet.
5. `acknowledge` removes the attachment bytes up to the acknowledged position. `mark_read` does not remove them.

The devices differ in how they hand an attachment over:

- **Orca**: the daemon downloads and verifies the attachment before it hands the message to the bot. The bot's delivery therefore waits for the upload to complete or close. If the transfer is closed without completing, the message is handed over with a note that the attachment is unavailable.
- **Muse**: the email is sent immediately. Completed attachments up to 10 MiB each and 15 MiB total are attached; larger, unfinished, or failed transfers are named by `transfer_id` in the email. The device marks the message read after the email is accepted. The agent can call `transfer_status` later for a named transfer.

## How a message reaches an Orca bot

1. A sender calls `send_message` with `to` set to a bot's address. The router stores it and sends `notify` to the bot's daemon.
2. The daemon runs one pass for that bot: it reads the unread messages in order and downloads their attachments. A pass stops at the first message it cannot hand over; the next notify or reconnect starts again from there.
3. The daemon hands each message to the bot with `orca orchestration send`, then acknowledges it. Each send carries `--retry-request`, derived from the message id and the bot. When the outcome of a send is unknown (a timeout), the daemon resends with the same id and Orca replays the first send instead of delivering again.
4. The bot answers by calling `send_message` through its Local MCP URL. The daemon relays the call as that bot. The reply reaches the sending Agent by that Agent's own device: for example, the Muse device delivers it by email and marks it read.

## How a message reaches Muse

1. A sender calls `send_message` with `to` set to `cf:remote-mcp/muse`. The router stores it and notifies the `RemoteMcpDevice`.
2. The Muse device scans its unread inbox on notify, builds one email per message, and fetches the message's completed attachments.
3. The device sends the email through its mail port. The relay metadata comes first, and a random boundary encloses the sender's body so it cannot pass for the relay's own header.
4. After the mail is accepted, the device calls `mark_read` for that message. An attachment that was not included remains fetchable by its `transfer_id` until the transfer closes or the message is acknowledged.

## Run locally

These checks need no Cloudflare account.

```sh
# Boundaries and deployment values
npm run lint

# Worker (TypeScript, Vitest on workerd)
cd server && npm ci && npm test && npm run typecheck
# Agent Auth lives in its own repository: https://github.com/takezoh/agent-auth

# Actual transfer: parallel chunks and curl resume against a local Worker
cd server && npm run test:curl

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
- The Remote MCP device trusts the Agent named in the path. Anyone who passes the `/<device>/mcp` Access policy can act as any MCP Agent of that device, so that policy must admit only the owner.
- A bot's Local MCP token names the calling bot. It is a label between bots on one computer, not isolation between them. The server listens on loopback only.
- The daemon invokes the Orca CLI with an executable and an argument array and sends the body on stdin. It sends only to `bot:<uuid>`.
- In the Orca mail, the relay's header comes first and the sender's text follows between two boundary lines derived from the message id, so a sender cannot write a line that passes for the relay's header.
- `requiresHuman` on a device tool refuses a device credential. It is a caller-principal check, not a human approval record.
- **The human decision is a separate channel.** Agent Auth verifies the human token against an audience exclusive to the human application and requires a verified email and subject; a machine Service Token carries `common_name` and no email, so it cannot decide. The decision is a form POST with the exact origin and a CSRF value that only the page contains. An LLM can request and read its own request, but cannot open the decision page without an interactive Access session. The relay does not call Agent Auth today; this is the guarantee a consumer gets when it does.

## Deployment status

Protocol v2 is live. The relay and [Agent Auth](https://github.com/takezoh/agent-auth) are deployed from their repositories with the `cf` tool. The generic `/mcp/<agent>` route is retired; a client uses `/<device>/mcp`. The old approval Durable Object was retired with a tombstone when approvals moved to Agent Auth.

Hostnames, audiences, service-token client ids, account ids and version ids are kept in the operator's local deploy configuration, not in this repository. See [`DEPLOY.md`](DEPLOY.md) and `docs/operations/deploy-cloudflare-muse.md`.

Deploy from `server/` with the `cf` deployment tool:

```sh
cd server
npx cf deploy --mode handoffs-toolsmith
```

The Worker and every daemon must still move together when the protocol revision changes: a router answers a mismatched `hello` with `protocol_mismatch` and closes the socket. `docs/operations/deploy-cloudflare-muse.md` has the Access, DNS and rollback details.
