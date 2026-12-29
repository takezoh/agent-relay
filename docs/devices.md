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
| server (`RemoteMcpDevice`) | Duet | `cf:duet` | `/duet/mcp` | `duet` | API fire of the owner's scheduled task (optional) | `list_messages` |
| server (`RemoteMcpDevice`) | Dots | `cf:dots:<subject hash>` | `/dots/mcp` | `dots` | MCP events | `list_messages` |
| daemon (`relayd t3`) | T3 | `ws:<client id>:<host>-t3` | `/device/ws` | none | none | none |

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
The Orca device declares one read-only device tool, `list_items`; any declared
Agent may call it.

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
The MCP handshake of Muse, Dots, and Duet with its delivery port configured
carries the delivery text (`protocol/notice.json`) as `instructions`. Orca bots are not clients of the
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

### Orca device tool

When configured with an Orca reader, the Orca device declares one read-only
tool in `hello.tools`. Any declared Agent may call it.

| Tool | Arguments |
|---|---|
| `list_items` | `bots?` (bot Agent ids; default every declared bot), `statuses?` (`needs_you`, `in_progress`, `waiting`, `planned`; default all four; at most 50 items per bot and status group), `closed_since?` (RFC 3339: also items closed at or after it), `worker_waits?` (also each running worker's `waiting_on_human`, four reads at a time; one not read before the call's deadline is `unknown`) |

Each item carries Orca's own fields: number, title, status, `done_means`,
wait, the Needs-you question with its asks and reply labels, the dispatch
links as `workers` (dispatch, title, state), the pull requests, the created,
updated and closed times, and `close_note` when a closed item has one. A bot Orca could
not read is listed with `ok: false` and its error; a bot whose items did not
all fit is `truncated`.

`worker_waits` reads `orca orchestration worker-show --json --full` for each
running worker and says `waiting_on_human`:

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
server stays on `127.0.0.1` and is not exposed to the network. The proxy hands
the request on as `Host: localhost:<port>`, so the server does not read the
Host header: the transfer URLs a bot gets from `list_attachments`,
`begin_transfer` and `transfer_status` name the host its tool was registered
with (`host.docker.internal` for a VM's bot, `127.0.0.1` otherwise).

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

## T3 device

The T3 device is implemented in `daemon/internal/devices/t3/` and runs as `relayd t3`, a process of its own with its own device id. It declares no Agents: it is a set of device tools on the T3 Code server, which listens on a sandbox VM's loopback. Any declared Agent calls them with `call_device_tool`.

The tools are T3's own MCP tools, declared as T3 lists them (`tools/list` at each `hello`; when T3 cannot be read the last list is declared again) and relayed unchanged to T3's `tools/call`. Only this allowlist is declared, in this order:

| Kind | Tools |
|---|---|
| Read | `t3_project_list`, `t3_project_read`, `t3_thread_list`, `t3_thread_read`, `t3_thread_search`, `t3_thread_wait` |
| Thread | `t3_thread_launch`, `t3_thread_send`, `t3_thread_interrupt`, `t3_thread_update`, `t3_thread_organize`, `t3_pending_request`, `t3_queue` |
| Workflow | `t3_workflow` (every action) |

Project and schedule management, the tools that act only inside a T3 thread, environment and MCP settings, and attachments are not declared; a call to one is `unknown_tool` and never reaches T3.

- **Authority**: T3 runs every call with the device's session, issued with `orchestration:read` and `orchestration:operate` only (subject `mcp-client`, one hour, replaced 10 minutes before it expires). That is T3's own boundary: settings, files, terminals and source control are out of reach, and T3 refuses a settings change from such a client (`capability_denied`). A thread the device launches runs at most `approval-required`/`default`, the caller ceiling T3 gives this session.
- **Repeats**: a call with `request_id` is answered once per (caller, `request_id`) for 10 minutes; a repeat while it runs is `busy`, and a call that never reached T3 is forgotten so its retry runs. `t3_thread_launch`, `t3_thread_send`, `t3_thread_interrupt` and `t3_thread_update` also get T3's `clientRequestId`, and `t3_workflow` `start` its `idempotencyKey`, derived from the caller and `request_id` (unless the caller set it), so T3 recognises the repeat after a device restart too.
- **Unkeyed operations**: `t3_thread_organize`, `t3_pending_request`, `t3_queue` and the `t3_workflow` actions other than `start` have no T3 retry key. If T3 ran one and the answer was lost on the way back (the hop failed), the device has not remembered it, so a retry with the same `request_id` runs it again.
- **Results**: T3's CallToolResult unchanged, `isError` included. A JSON-RPC invalid-params answer is `invalid_arguments`; T3 being unreachable is `tool_failed`.
- **Device id**: `relayd t3` uses the Orca device's Service Token, so its host name (`<OS host name>-t3` by default) must differ from the Orca device's; the same name would make the two devices one.
- **Reaching T3**: with `--vm`, each call is `sbx exec -i <VM> <relayd> t3-call`. The VM's relayd holds the T3 session in its state directory; the Service Token stays on the host. See [`daemon/README.md`](../daemon/README.md#the-t3-device).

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
| Duet fire | The message ids, one per line. |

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
at `cf:duet/duet`. It exposes the shared MCP tools and adds none of its own.

Its delivery port is optional: `DUET_FIRE_URL` and `DUET_FIRE_TOKEN` name a
scheduled task of the owner that tells Duet about new messages. Without both,
Duet has no delivery port, no scan, and the usual idle rule. With them:

- **Delivery**: one POST for every message that is neither notified nor read.
  Its `text` is the message ids, one per line, and nothing of the messages.
  After the API accepts it, the device records each message with
  `mark_notified`; Duet reads and acknowledges the messages itself.
- **Pace**: at most one fire every 3 minutes, because the API allows 30 per hour
  and task. The first message fires at once. The device's alarm (every
  `RELAY_MCP_KEEPALIVE_SECONDS`) sends what arrived in between.
- **Retry**: after a refused or failed fire the messages stay unnotified, and
  the alarm fires again after the pace or a longer `Retry-After`. The API has no
  idempotency key, so a fire whose answer was lost can start the task twice.
- **Declaration**: the alarm keeps Duet declared, so it stays reachable when it
  has not called the relay for longer than the idle period. Its first MCP call
  still registers it.

See [Duet notifications](operations/duet-fire.md) for the setup.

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
