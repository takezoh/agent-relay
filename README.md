# Agent Relay

Agent Relay carries messages between Agents on different devices. A **Device** is the unit of authentication and connection. An **Agent** is declared by exactly one device and is addressed as `<device_id>/<agent_id>`. The relay defines one operation set in `protocol/tools.json`; each device exposes the subset its Agents need. The inbox is common. A device that delivers messages does so through its own port: it reads its Agent's unread messages and hands them over. The concrete devices in this repository are described in [`docs/devices.md`](docs/devices.md).

The relay runs as one Cloudflare Worker. `MessageRouter` and `RemoteMcpDevice` are Durable Objects; the Handoff surface has its own object; attachment bytes live in R2. A device is hosted by a daemon process or by the server process; the host is an implementation detail, not part of the router contract. A daemon host keeps a state directory: the Local MCP tokens.

[Agent Auth](https://github.com/takezoh/agent-auth) is a separate Worker and repository for human approval. It is not an identity provider; Cloudflare Access does identity. The relay does not call Agent Auth today. It is available to devices and consumers that need one exact human decision over a frozen operation.

## Components

```text
Remote MCP host                              Daemon host
        │ POST /<device>/mcp                          ▲ device port
        │ (Access, owner login)                       │ Local MCP /t/<token>/mcp
        ▼                                             │
┌─ Cloudflare Worker (server/) ─────────────┐   daemon/ (Go, one per computer)
│ RemoteMcpDevice DO instances              │         │ WSS /device/ws
│   independent device hosts                │         │ (Access Service Token)
│        │ one frame per request (binding)  │         │
│        ▼                                  │         │
│ MessageRouter DO  "router"  ◀─────────────┼─────────┘
│   devices, Agents, inboxes, read state    │
│   attachment metadata; bytes in R2        │
└───────────────────────────────────────────┘
```

- **Router** (`server/src/router/`). One `MessageRouter` Durable Object named `router`. It keeps the device directory, each device's Agent list, the messages, and read state. It has no public MCP endpoint: every caller is a device, on a WebSocket or, inside the Worker, one frame per request.
- **Device mounts** (`server/src/mounts/mcp/`). `/<device>/mcp` serves the MCP surface of one device. The device implementations live under `server/src/devices/`; their concrete behavior, addresses and tool surfaces are in [`docs/devices.md`](docs/devices.md).
- **Device hosts**. The daemon process (`daemon/`) runs one `relayd` per computer, hosts a device, provides the Local MCP server, and connects to the router over WSS. The server process (`RemoteMcpDevice`) hosts a device per `/<device>/mcp`. The router sees the Device, not the host.
- **Attachments and handoff surfaces** (`server/src/surfaces/`). `/cap/transfers/...` serves capability-scoped uploads and downloads. Handoff is an opt-in surface, not part of the device contract.
- **Human approval** ([agent-auth](https://github.com/takezoh/agent-auth)). A separate service with its own origin and two Access applications (machine Service Token, human interactive login). It stores one immutable operation per request, binds the designated approver, and serves the decision page. Consumers call `request_approval` / `get_approval_status` and execute only from the frozen operation. The relay is not a consumer today.

The Go module lives at the repository root (`github.com/takezoh/agent-relay`). Go's `internal` rule keeps `daemon/internal/*` private to `daemon/`.

```text
server/src/
  contract/      The Agents-on-Device contract shared by router and devices
  router/        MessageRouter, domain rules, store, transfers
  devices/       Device implementations
  mounts/mcp/    /<device>/mcp host and the host-device boundary
  adapters/      MCP JSON-RPC framing and tool results
  surfaces/      Handoff and /cap/transfers
  edge/          Worker entry, routes, authentication, settings
  shared/        Identity and settings helpers
daemon/internal/
  contract/      The Go side of the device contract
  host/          The generic device host loop
  transport/     The WSS connection
  devices/       Device implementations
protocol/        Frames, JSON Schema, fixtures, tools.json
```

## Model

- **Host**: the process that hosts a device: the daemon process or the server process. The router does not see the host.
- **Device**: the unit of authentication and connection. The Worker derives the device id from the credential: `ws:<client id>[:<host>]` for a device hosted by a daemon, or a Cloudflare device id from the Access identity. A device cannot claim another device id in a frame.
- **Agent**: lives on exactly one device, which declares it. Its address is `<device_id>/<agent_id>`. An Agent sends and receives.
- **Sender**: a message comes from an Agent or from the device itself. The sender is tagged (`kind: agent | device`) with the device id always present, so nothing has to be inferred from an address string. A device sends and never receives: it has no inbox, no read position and no reply target.
- **Delivery port**: the device's own mechanism for handing a message to its Agent, such as a bot chat or an email. The router never sees the port; it only stores messages and notifies the device.
- **Delivery** is storing the message in the recipient's inbox, inside `send_message`. There is no queue and no retry state on the router. Only an Agent receives.
- **notify** tells a connected device that one of its Agents has a message the device has not notified yet. It is a hint. The router sends it after each stored message (over the socket, or as a wake-up of a Remote MCP device's object) and again after every `hello`.
- **Notification** is the recipient device's own record: `mark_notified(message_id)` moves a message from `delivered` to `notified`, once per message (a device may deliver out of order, so there is no position). The device scans `list_messages` with `unnotified_only`.
- **Read state** is the recipient's cumulative read position plus per-message receipts. `acknowledge(message_id)` advances the position to that message; it and every earlier message are read. `mark_read(message_id)` marks only that message, leaving earlier messages unread. The message field `state` (`delivered`, `notified` or `read`) is the whole of it. A device that sent a message cannot see its state, because reading is the recipient's.
- **Retention**: messages are deleted 7 days after they were created, read or not. An MCP Agent stops being declared 7 days after its last call; the next call declares it again. An upload that never completes is closed at its deadline; attachment bytes are removed when the transfer closes or the message is acknowledged.

The full contract, with frames, rules and boundaries, is in `protocol/README.md`. Concrete devices and their read operations are in [`docs/devices.md`](docs/devices.md).

## Tools

`protocol/tools.json` is the operation set. A device exposes a subset to its Agents (`allowedOps`); `tools/list` is authoritative. The relay does not force one identical surface on every device.

| Group | Operations |
|---|---|
| Directory and device | `list_agents`, `list_devices`, `get_device_tools`, `call_device_tool` |
| Messaging | `send_message`, `list_messages`, `get_message`, `acknowledge`, `mark_read` |
| Transfers | `begin_transfer`, `transfer_status`, `complete_transfer`, `abort_transfer` |
| Handoff | `allocate_handoff`, `get_handoff_status` |

A device may hide message retrieval from its Agent when the device itself owns retrieval. It may hide `acknowledge` / `mark_read` when it records read state itself. The handoff tools require an enabled handoff configuration and an authorized caller. The current per-device surfaces are in [`docs/devices.md`](docs/devices.md).

`send_message` takes `to`, `body`, optional `subject`, `reply_to`, `attachments`, and `idempotency_key`. `attachments` is an array of at most ten distinct transfer IDs; the sender, Agent or device, uploads them and the recipient Agent downloads them. There is no message category: `from` and `reply_to` carry the whole shape.

```json
{
  "message_id": "msg_0123456789ab",
  "from": { "kind": "agent", "device_id": "cf:example", "agent_id": "agent" },
  "to": "ws:client-id:workstation/<uuid>",
  "subject": "CI is red",
  "body": "…",
  "reply_to": null,
  "thread_id": "msg_0123456789ab",
  "state": "delivered",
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

`send_message` refuses an empty body, a body over 64 KiB, a recipient on an unreachable device (`device_unreachable`), an Agent its device does not declare (`unknown_agent`), a `reply_to` naming a message a device sent (`message_not_replyable`), and an attachment that is closed, owned by someone else, or already attached to another message (`attachment_unavailable`). The 64 KiB limit keeps a stored message small enough for one delivery step.

## Attachments

A transfer is created before the message:

1. `begin_transfer` creates a transfer in `uploading` state and returns chunk descriptors.
2. The sender uploads chunks with the capability, then calls `complete_transfer`.
3. `send_message` accepts `uploading` or `complete` transfers. It stores the message and sends `notify` immediately; it does not wait for the upload.
4. The recipient's device sees `attachments[]` refs. `transfer_status` returns the completed chunks and a download descriptor; a missing chunk is not downloadable yet.
5. `acknowledge` removes the attachment bytes up to the acknowledged position. `mark_read` does not remove them.

A device delivers a notification that carries only the message id; the Agent lists the attachments of that message and fetches the chunks itself. The device-specific policies are in [`docs/devices.md`](docs/devices.md).

## Delivery

1. A sender calls `send_message`. The router stores the message and sends `notify` to the recipient's device.
2. The device reads its Agent's unread messages. This read operation belongs to the device and is not necessarily exposed to the Agent.
3. The device delivers a notification through its port: the message id and the one text every delivery carries (`protocol/notice.json`).
4. The Agent reads the message with `get_message`, and records read state with `acknowledge` or `mark_read`. The device never moves the read position itself.
5. The Agent answers with `send_message`. The reply is stored and delivered to the sender's device by the same steps.

Concrete flows, ports and tool surfaces are in [`docs/devices.md`](docs/devices.md).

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

`go test -race ./...` needs cgo and a C compiler. Device-specific end-to-end checks are documented in [`docs/devices.md`](docs/devices.md).

For daemon configuration, continuous operation and secret storage, see `daemon/README.md`. For Worker settings, see `server/README.md`.

## Security assumptions

- **The credential alone establishes the device.** The Worker derives the device id from the verified Access JWT (or the stub credentials in tests) and passes it to the router. A frame cannot claim another device.
- **A device speaks for itself and for its Agents.** A `call` is tagged: `sender: {kind: "agent", agent_id}` must name an Agent the calling device declared (else `unknown_agent`), and `sender: {kind: "device"}` is the device itself, limited to `list_agents`, `list_devices`, `send_message` and the transfer operations (else `agent_only`).
- `DEVICE_AUTH` denies by default. `/device/ws` and each `/<device>/mcp` are verified against separate Access audiences.
- A Remote MCP device trusts the Agent named in the path. Anyone who passes the `/<device>/mcp` Access policy can act as any MCP Agent of that device, so that policy must admit only the owner.
- A device's local MCP token names the calling Agent. It is a label between Agents on one computer, not isolation between them. A local server listens on loopback only.
- `requiresHuman` on a device tool refuses a device credential. It is a caller-principal check, not a human approval record.
- **The human decision is a separate channel.** Agent Auth verifies the human token against an audience exclusive to the human application and requires a verified email and subject; a machine Service Token carries `common_name` and no email, so it cannot decide. The decision is a form POST with the exact origin and a CSRF value that only the page contains. An LLM can request and read its own request, but cannot open the decision page without an interactive Access session. The relay does not call Agent Auth today; this is the guarantee a consumer gets when it does.

Device-specific security (mail framing, Local MCP, sandbox paths) is in [`docs/devices.md`](docs/devices.md).

## Deployment status

Protocol v1 is the only revision; there is no compatibility layer. The relay and [Agent Auth](https://github.com/takezoh/agent-auth) are deployed from their repositories with the `cf` tool. The generic `/mcp/<agent>` route is retired; a client uses `/<device>/mcp`. The old approval Durable Object was retired with a tombstone when approvals moved to Agent Auth.

Hostnames, audiences, service-token client ids, account ids and version ids are kept in the operator's local deploy configuration, not in this repository. See [`DEPLOY.md`](DEPLOY.md).

Deploy from `server/` with the `cf` deployment tool:

```sh
cd server
npx cf deploy --mode handoffs-toolsmith
```

The Worker and every daemon must still move together when the protocol revision changes: a router answers a mismatched `hello` with `protocol_mismatch` and closes the socket.
