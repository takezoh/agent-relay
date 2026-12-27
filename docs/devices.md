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
| daemon (`relayd`) | Orca | `ws:<client id>[:<host>]` | `/device/ws` | Orca bot ids | `orca orchestration send` | `list_messages` |
| server (`RemoteMcpDevice`) | Muse | `cf:remote-mcp` | `/muse/mcp` | `muse` | Gmail email | `list_messages` |
| server (`RemoteMcpDevice`) | Duet | `cf:duet` | `/duet/mcp` | `duet` | none; shared MCP tools | `acknowledge` / `mark_read` |
| server (`RemoteMcpDevice`) | Dots | `cf:dots:<subject hash>` | `/dots/mcp` | `dots` | MCP events | `list_messages` |

`Read operation` is what the device uses to find the messages it has not
notified yet (one receipt per message, `mark_notified`; a device may deliver out
of order, so there is no position). No device advances the recipient's read
position: each one delivers a notification that carries only the message id, and
the Agent acknowledges when it has processed the message. The Agent's own tool
surface may be smaller; see the next table.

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
The Orca device declares three read-only device tools (`list_items`,
`get_item`, `get_worker`), and `decide` when the daemon has an Agent Auth
configuration; any declared Agent may call them. With `decide` and a configured
Agent Briefing caller it also declares `answer`, which only that one caller may
call.

| Relay operation | Orca device | Muse | Duet | Dots |
|---|---|---|---|---|
| `list_agents`, `list_devices`, `send_message`, `get_device_tools`, `call_device_tool` | yes | yes | yes | yes |
| `list_messages` | yes | yes | yes | yes |
| `get_message` | yes | yes | yes | yes |
| `acknowledge`, `mark_read` | yes | yes | yes | yes |
| `mark_notified` (device-only) | no | no | no | no |
| `begin_transfer`, `transfer_status`, `list_attachments`, `complete_transfer`, `abort_transfer` | yes | yes | yes | yes |
| `allocate_handoff`, `get_handoff_status` | conditional | conditional | conditional | conditional |

Every Agent can list its own inbox: a notification can be missed, and the
message state (`delivered`, `notified`, `read`) tells it what it has already
read. Devices also hide `mark_notified`, which only they call while scanning.
The MCP handshake of Muse and Dots carries the delivery text
(`protocol/notice.json`) as `instructions`. Orca bots are not clients of the
relay's MCP, so their device puts the same text in the mail.

## Orca device

The Orca device is implemented in `daemon/internal/devices/orca/` and runs on
the daemon host. It declares the Orca bots it can reach as Agents.

- **Inbox**: the Orca device reads the messages its bot's inbox still has
  unnotified (`unnotified_only`). It never acknowledges and never moves a read
  position; the bot does that itself. `mark_notified` is not offered to the bot.
- **Delivery**: each message becomes one notification with `orca orchestration
  send`: the message id and the delivery text, nothing else. After Orca accepts
  the send, the device records it with `mark_notified` — the router keeps the
  record, so a pass that re-reads the inbox, and a restart, send nothing twice.
  The send is keyed by `--retry-request` (message id, bot and the notification
  format version, so a changed shape gets a new id instead of reusing one with
  a different input), so a resend after a failed send is replayed by Orca
  instead of delivered twice; a failed send stays unnotified and is therefore
  retried. A pass stops at the first message it cannot hand over; the next
  `notify` or reconnect resumes.
- **Attachments**: not downloaded by the device. The bot lists them with
  `list_attachments` for the message id and fetches the chunks itself; they stay
  until it acknowledges the message or the transfer closes.
- **Local MCP**: `relayd` serves `http://127.0.0.1:8765/t/<agent token>/mcp` by
  default. The token names the calling bot. The listener is loopback only; a
  sandbox VM reaches it through `host.docker.internal` or `relayd mcp-stdio`.
  See [`daemon/README.md`](../daemon/README.md).

### Orca device tools

When configured with an Orca reader, the Orca device declares three read-only
tools in `hello.tools`, and `decide` when the daemon has an Agent Auth
configuration (`--agent-auth-origin`, `--agent-auth-approver`). Any declared Agent
may call them. With `decide` and `--briefing-caller` it also declares `answer`,
which answers `forbidden` to every caller but that one.

| Tool | Arguments |
|---|---|
| `list_items` | `bots?` (bot Agent ids; default every declared bot), `statuses?` (`needs_you`, `in_progress`, `waiting`, `planned`; default all four), `closed_since?` (RFC 3339: also items closed at or after it), `limit?` (1–100 per bot, default 50), `worker_waits?` (also each running worker's `waiting_on_human`, read as `get_worker` reads it, four at a time; one not read before the call's deadline is `unknown`) |
| `get_item` | `bot`, `item` (number), `after_event?` |
| `get_worker` | `bot`, `dispatch` |
| `decide` | `decisions` (1–20: `bot`, `item`, `question_event`, and one `{ask, choices}` per ask), or `approval_id` |
| `answer` | `decisions`, as `decide`; the relay's `request_id` (32 lower-case hex) is required |

A `list_items` (and `get_item`) item carries `close_note`, Orca's closing note, when a closed item has one.

`get_worker` reads `orca orchestration worker-show --json --full` and returns
`state`, `stage`, `liveness`, `activity` (the worker agent's status as Orca
records it: `working`, `blocked`, `waiting` or `done`) and `waiting_on_human`:

- `yes` when Orca's wait probe names a prompt only a human can answer, or the
  live agent is `blocked` or `waiting`. That is Orca's own rule: its bot
  sidebar marks such an agent as needing you, and a Claude chat worker at a
  permission prompt reads `blocked`.
- `no` when the live agent is `working` or `done` (idle at its prompt, waiting
  for mail), or the worker has exited.
- `unknown` otherwise, for example when Orca cannot prove the worker is live.

The concise `worker-show` is not used: it prints a background task or a stalled
model in place of the agent's status, and its `waitingOnHuman` is `unknown` for
every chat worker, because Orca's wait probe does not run for them. A bot on
this computer may run a worker on a paired server; this computer then keeps
only a summary of it (no projection, the server's name), and the device reads
the worker again with `--environment <server>`, with an executors file too:
the executor that holds the bot reads it through its Orca's pairing.

`decide` makes an answer to a Needs-you question the owner's before any bot
gets it:

- **A call sends nothing.** With `decisions`, the device checks each one
  against the live item (still Needs you, the same question event, each ask
  answered with its own labels), refuses a question another approval holds
  (`already_decided`), freezes the decisions and the verified caller in Agent
  Auth (tool `orca.decide`, the owner as approver, 15 minutes) and returns the
  approval URL. With `approval_id`, it only reports.
- **The daemon sends after approval.** Each approval has an executor in the
  daemon that reads Agent Auth every 2 seconds. On approval it saves the
  operation Agent Auth returned and sends only that: per item, it skips one that
  left Needs you or asks a new question (`stale`), and otherwise sends one mail
  to the chat that owns the item (`orca orchestration send --item`, the
  daemon's `--send-type`), keyed by `--retry-request`; a send whose outcome is
  unknown is repeated with the same key, so Orca replays it rather than
  delivering twice. A bot whose items Orca cannot read at that moment (its
  server offline) does not use the approval up: its decisions wait, still
  reserved and shown as `sending`, and are read again with growing pauses (at
  most 5 minutes) and checked as above right before they are sent; only if
  Orca stays unreadable until 10 minutes before Agent Auth forgets the request
  (24 hours) do they fail. It then completes the Agent Auth request with the
  per-item outcomes. Nobody has to call again.
- **One decision per question.** `list_items` shows the record as
  `question.decision`, and a question opens again only when its approval was
  denied or expired, or its send went stale or was refused; a send that stays
  unknown may have reached the bot and keeps it closed. The record covers only
  decisions made through `decide`.
- **Restart.** The approvals, their saved operations and the record live in
  `<state-dir>/orca-decisions.json`; a restarted daemon resumes them, and an
  approval with no saved operation is never sent. A send is marked as started
  before it runs, so one the resumed daemon cannot confirm is recorded as
  unknown, never as failed or stale.

`answer` sends the answers the owner chose and sent on Agent Briefing's screen,
with no Agent Auth approval:

- **One caller.** The device compares the `caller` of the `tool_call` with
  `--briefing-caller` (`AGENT_RELAY_BRIEFING_CALLER`), the exact Agent address
  `<device id>/<agent id>` of Agent Briefing. The router sets `caller` from the
  verified credential of the calling device and the Agent it declared, and
  arguments cannot set it, so only a holder of Agent Briefing's own Service
  Token can match it. Any other caller gets `forbidden`, before Orca or the
  state file is read.
- **The same checks, the same executor.** The device checks each decision
  against the live item as `decide` does. An answer to a question that changed
  is a `stale` result for that question and is not sent; a question another
  approval or send holds is a `failed` result; an ask or a label the question
  does not have refuses the whole call. The rest become one record in
  `orca-decisions.json`, ID `direct-<request_id>`, already `sending`, with the
  device's own canonical copy as the operation it sends from. The executor
  `decide` uses sends it (re-read before each send, `--retry-request`, resume
  on restart) and never calls Agent Auth for it. The mail is the one `decide`
  sends, except that its last line says the owner chose the answer on Agent
  Briefing's screen.
- **Nothing sent, said only when certain.** A first call holds its
  `request_id` from the check for a record until it has made the record or
  failed; another first call with it meanwhile gets `busy`. A first call that
  cannot read Orca has made no record and no other call could, so it answers
  `not_sent`.
- **A repeat is a read.** A call with the same `request_id` returns that
  record's status (`sending` or `completed`) and per-question results for as
  long as the record is kept, and never sends: this is how a retry after a lost
  response, and the screen's progress, are served. The same `request_id` with
  other decisions is `invalid_arguments`.
- **One decision per question, across both tools.** `decide` refuses a
  question an `answer` record holds (`already_decided`), and `answer` does not
  send a question a pending approval holds.

### How a message reaches an Orca bot

1. A sender calls `send_message` with `to` set to a bot's address. The router
   stores it and sends `notify` to the Orca device's host.
2. `relayd` runs one pass for that bot: the Orca device reads the unread
   messages in order.
3. The Orca device sends each one to the bot with `orca orchestration send` as a
   notification: the message id and the delivery text.
4. The bot reads the message with `get_message`, acknowledges it when it is
   done, and answers by calling `send_message` through its Local MCP URL.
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

### Orca mail

The mail is the notification, not the message, so there is no boundary: nothing
the sender wrote is in it. It carries the message id and the delivery text.

## Muse

Muse is a `RemoteMcpDevice` Durable Object. A client reaches it at `/muse/mcp`
behind its own Access application (owner login). Its Agent is `muse`, addressed
as `cf:remote-mcp/muse`.

- **Inbox**: the device scans the messages it has not notified on `notify`
  (`unnotified_only`). The Agent can also list its own inbox.
- **Delivery**: one email per message through the device's mail port. The body
  is the message id and the delivery text; nothing else — no body, no sender, no
  reply line, no attachment line. The Agent reads the message with
  `get_message` by that id. After the mail is accepted the device records it with
  `mark_notified`; a failed send stays unnotified and is retried. The device
  never marks the message read: the Agent acknowledges it, and it also reads its
  unread inbox on its own turns, so a lost mail does not lose the message.
- **No relay copy**: the delivered mail is a notification, not a record; the
  message itself stays in the relay for the retention period, and its `notified`
  state prevents a second send.
- **Attachments**: the Agent lists them with `list_attachments` for the message
  id and fetches the chunks it needs, in parallel, with the returned descriptor.
  The files stay in Relay until the transfer closes or the message is
  acknowledged.
- **Tool surface**: `list_messages`, `get_message`, `acknowledge`, `mark_read`,
  `list_attachments`, transfers and the shared directory/device tools are served;
  `mark_notified` is the device's own.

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

| Port | What a delivery looks like |
|---|---|
| Orca mail | The message id and the delivery text; nothing about the sender. |
| Muse email | The message id and the delivery text. |
| Dots event | `data.message_id`, signed with the subscription secret. |

### How a message reaches Muse

1. A sender calls `send_message` with `to` set to `cf:remote-mcp/muse`. The
   router stores it and notifies the `RemoteMcpDevice`.
2. The device scans the messages it has not notified on notify and builds one email per message.
3. The device sends the email through its mail port.
4. The Agent reads the message with `get_message` and acknowledges it when it is
   done. An attachment stays fetchable by its `transfer_id` until the transfer
   closes or the message is acknowledged.

## Duet

Duet is a `RemoteMcpDevice` Durable Object at `/duet/mcp`, with Agent `duet`
at `cf:duet/duet`. Its runtime adds no behavior: no delivery port, no unread
scan, no device-specific tools. It exposes the shared MCP tools.

## Dots

Dots is a `RemoteMcpDevice` Durable Object at `/dots/mcp`. Its device id is
`cf:dots:<subject hash>` and its Agent is `dots`. It has an event stream and an
notification scan: `onNotify` reads unnotified messages into the event queue, and its alarm
keeps the scan and delivery moving. It exposes the shared MCP tools.

Each `inbox.unread` event is the delivery and carries `data.message_id` only
(the outbox is keyed by subscription and message id, so one message is one
event). The signature is what says the event came from the relay; the Agent
reads the message by that id. A message is marked notified once its events are
in the outbox; their delivery and retries are the outbox's own.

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
- The Orca mail and the Muse email carry no sender text, so there is nothing to
  frame: they are the message id and the delivery text.
- Agent Auth is not called by the relay today. The human-decision guarantee is
  described in [`../README.md`](../README.md).
