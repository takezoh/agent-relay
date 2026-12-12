# Devices

The router sees **Devices**. A **Device** is the unit of authentication and
connection. An **Agent** is declared by exactly one device and is addressed as
`<device_id>/<agent_id>`. A device is hosted by a process: the daemon process
(`relayd`) or the server process (`RemoteMcpDevice`). The Agent-facing MCP is
hosted with the device. The host is an implementation detail; the router does
not see it. The contract and the generic model are in [`../README.md`](../README.md)
and [`../protocol/README.md`](../protocol/README.md).

This page describes the concrete devices in this repository. A new device
implements the same contract; it does not add a new router operation.

## Hosts and devices

| Host | Device | Device id | Mount | Agent ids | Delivery port | Read operation |
|---|---|---|---|---|---|---|
| daemon (`relayd`) | Orca | `ws:<client id>[:<host>]` | `/device/ws` | Orca bot ids | `orca orchestration send` | `acknowledge` |
| server (`RemoteMcpDevice`) | Muse | `cf:remote-mcp` | `/muse/mcp` | `muse` | Gmail email | `mark_read` |
| server (`RemoteMcpDevice`) | Duet | `cf:duet` | `/duet/mcp` | `duet` | none; shared MCP tools | `acknowledge` / `mark_read` |
| server (`RemoteMcpDevice`) | Dots | `cf:dots:<subject hash>` | `/dots/mcp` | `dots` | MCP events | `acknowledge` / `mark_read` |

`Read operation` is what the device uses. The Agent's own tool surface may be
smaller; see the next table.

The daemon host is generic (`internal/host`): it owns the WSS loop, Agent-call
matching and notify dispatch. The current binary composes the Orca device
(`internal/devices/orca/device`); Orca-specific configuration, inventory and
doctor commands remain in `cmd/relayd`. The server host selects a device runtime
per `/<device>/mcp` route. The router sees only the Device.

## Hosts

### Daemon host (`relayd`)

One `relayd` per computer. It connects to `GET /device/ws` with an Access
Service Token, derives the device id from the credential, and hosts the Orca
device. The daemon is the host, not the device.

### Server host (`RemoteMcpDevice`)

A Durable Object host reached at `/<device>/mcp`. It selects the device runtime
for the route and serves the Agent-facing MCP. Muse, Duet and Dots run here.

## Tool surfaces

`protocol/tools.json` is the relay's operation set: the MCP tools a mount serves,
with `tools/list` authoritative. A device additionally publishes its own tools
to the router (`hello.tools`, `tools_snapshot`); they appear in no mount's
`tools/list` and are reached with `get_device_tools` and `call_device_tool`.

| Relay operation | Orca device | Muse | Duet | Dots |
|---|---|---|---|---|
| `list_agents`, `list_devices`, `send_message`, `get_device_tools`, `call_device_tool` | yes | yes | yes | yes |
| `list_messages`, `get_message` | no; the Orca device reads internally | no | yes | yes |
| `acknowledge`, `mark_read` | yes | no | yes | yes |
| `begin_transfer`, `transfer_status`, `list_attachments`, `complete_transfer`, `abort_transfer` | yes | yes | yes | yes |
| `allocate_handoff`, `get_handoff_status` | conditional | conditional | conditional | conditional |

The Orca device hides `list_messages` and `get_message` from bots because it
owns message retrieval and attachment download. Muse hides the message-read
operations because its device marks delivered messages read itself. Duet and
Dots have no `allowedOps` filter and expose the shared tools.

## Orca device

The Orca device is implemented in `daemon/internal/devices/orca/` and runs on
the daemon host. It declares the Orca bots it can reach as Agents.

- **Inbox**: the Orca device reads unread messages for a bot with
  `list_messages` and acknowledges after handing them over. The bot's Local MCP
  does not expose `list_messages` or `get_message`.
- **Delivery**: each message is sent with `orca orchestration send`. The send is
  keyed by `--retry-request` (message id and bot), so an unknown outcome is
  replayed by Orca instead of delivered twice. A pass stops at the first message
  it cannot hand over; the next `notify` or reconnect resumes.
- **Attachments**: before delivery, the Orca device downloads and verifies the
  chunks, then saves the file and names it in the Orca mail. The hand-over waits
  for the upload to complete or close. A transfer that closes without completing
  is delivered with a note that the attachment is unavailable.
- **Local MCP**: `relayd` serves `http://127.0.0.1:8765/t/<agent token>/mcp` by
  default. The token names the calling bot. The listener is loopback only; a
  sandbox VM reaches it through `host.docker.internal` or `relayd mcp-stdio`.
  See [`daemon/README.md`](../daemon/README.md).

### How a message reaches an Orca bot

1. A sender calls `send_message` with `to` set to a bot's address. The router
   stores it and sends `notify` to the Orca device's host.
2. `relayd` runs one pass for that bot: the Orca device reads unread messages
   in order and downloads their attachments.
3. The Orca device hands each message to the bot with `orca orchestration send`,
   then acknowledges it.
4. The bot answers by calling `send_message` through its Local MCP URL.
   `relayd` relays the call as that bot.

### Sandbox VMs reaching the Local MCP server

A bot inside a sandbox VM calls the Local MCP server through
`host.docker.internal`, or through `relayd mcp-stdio` inside the VM when its
executor names the VM's relayd (Orca refuses a plain-http URL that is not on
localhost). The sbx proxy forwards that name to the host's `localhost`, so the
server stays on `127.0.0.1` and is not exposed to the network.

- The sbx network policy must allow the MCP port on the host, for example
  `sbx policy allow network localhost:8765`. The default policy blocks
  localhost.
- Measured from inside the `orca.sbx` VM on the Linux host (read-only checks):
  `host.docker.internal` resolves to `fe80::1`, and
  `http://host.docker.internal:18653/` reaches a host service and returns its
  HTTP answer. The raw gateway address `172.17.0.0` is not routable (the proxy
  returns 502 "no route to host"), so the name must be used.

### Orca mail boundary

The relay's header comes first. The sender's text follows between two boundary
lines derived from the message id, so a sender cannot write a line that passes
for the relay's header.

## Muse

Muse is a `RemoteMcpDevice` Durable Object. A client reaches it at `/muse/mcp`
behind its own Access application (owner login). Its Agent is `muse`, addressed
as `cf:remote-mcp/muse`.

- **Inbox**: the device scans unread messages on `notify`. The Agent's MCP does
  not expose `list_messages` or `get_message`.
- **Delivery**: one email per message through the device's mail port. The body
  is the mail body, then one line naming the reply target — only when an Agent
  sent the message — and, when there are attachments, one line naming
  `list_attachments` for the message. Nothing else is added: a message a device
  sent carries no reply line and no sender line, because the device cannot
  receive. The device calls `mark_read` after the mail is accepted.
- **No relay copy**: the delivered mail in the mailbox is the record; the claim
  row only prevents a second send.
- **Attachments**: the mail names `list_attachments` for the message; the Agent
  lists its attachments there and fetches the chunks it needs, in parallel, with
  the returned descriptor. The files stay in Relay until the transfer closes or
  the message is acknowledged.
- **Tool surface**: no `list_messages`, `get_message`, `acknowledge`, or
  `mark_read`; `list_attachments`, transfers and the shared directory/device
  tools remain.

## Senders that are not Agents

A message comes from an Agent or from the device itself. The router reports the
sender as `from`, tagged (`kind: agent` with `device_id` and `agent_id`, or
`kind: device` with `device_id`), never as a bare string: a device id may
contain `/`, so `<device_id>` and `<device_id>/<agent_id>` would be ambiguous.

A device calls as itself with `sender: {kind: "device"}` and may only
`list_agents`, `list_devices`, `send_message` and the transfer operations. It
uploads its own attachments and the recipient Agent downloads them; it cannot
read a box, acknowledge a message, or see whether what it sent was read. A
message a device sent has no reply target: `reply_to` naming it is
`message_not_replyable`.

| Port | What a device-sent message looks like |
|---|---|
| Orca mail | `from=<device_id>` in the relay header, and no "how to answer" paragraph. |
| Muse email | The body and, with attachments, the `list_attachments` line; no reply line and no sender line. |

### How a message reaches Muse

1. A sender calls `send_message` with `to` set to `cf:remote-mcp/muse`. The
   router stores it and notifies the `RemoteMcpDevice`.
2. The device scans its unread inbox on notify and builds one email per message.
3. The device sends the email through its mail port.
4. After the mail is accepted, the device calls `mark_read` for that message. An
   attachment stays fetchable by its `transfer_id` until the transfer closes or
   the message is acknowledged.

## Duet

Duet is a `RemoteMcpDevice` Durable Object at `/duet/mcp`, with Agent `duet`
at `cf:duet/duet`. Its runtime adds no behavior: no delivery port, no unread
scan, no device-specific tools. It exposes the shared MCP tools.

## Dots

Dots is a `RemoteMcpDevice` Durable Object at `/dots/mcp`. Its device id is
`cf:dots:<subject hash>` and its Agent is `dots`. It has an event stream and an
unread scan: `onNotify` reads unread messages into the event queue, and its alarm
keeps the scan and delivery moving. It exposes the shared MCP tools.

Each subscription watches the authenticated owner's inbox. The Worker sends
signed verification challenges and unread events through the HTTPS egress
service. See [Deploy the Dots egress service](operations/deploy-cloudflare.md#deploy-the-dots-egress-service)
for the Access settings, callback allowlist, and subscription check.

## Device-specific security

- `relayd`'s Local MCP token is a label between bots on one computer, not
  isolation between them. It listens on loopback only.
- Each MCP device route has its own Access application and audience. The
  `RemoteMcpDevice` trusts the Agent named in the path; the policy must admit
  only the owner.
- The Orca mail separates relay metadata from sender text: a sender cannot
  write a line that passes for the relay's own header. The Muse email adds no
  framing of its own; it is the message body plus the reply and attachment lines.
- Agent Auth is not called by the relay today. The human-decision guarantee is
  described in [`../README.md`](../README.md).
