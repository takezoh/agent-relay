# Router–device protocol (v2)

The router (the `MessageRouter` Durable Object) and every device exchange the frames below over one WebSocket per connection. A device is anything that hosts Agents: the Go daemon (Orca bots) and the Remote MCP device (MCP clients such as Muse) speak the same protocol. The JSON Schema and fixtures in this directory are the language-independent contract.

| Implementation | Location |
|---|---|
| Router (TypeScript) | `server/src/contract/frames.ts`, `server/src/router/` |
| MCP devices (TypeScript) | `server/src/contract/frames.ts`, `server/src/devices/`, `server/src/mounts/mcp/` |
| Daemon (Go) | `daemon/internal/contract/` |
| Embedded contract for Go | `protocol/protocol.go` (`version`, `tools.json`) |

## Model

- **Device**: the unit of authentication and of connection. The router derives its `device_id` from the credential, never from a frame. There is one kind of device: every device holds a WebSocket, receives `notify`, and reads its inbox with `agent_call`.
- **Agent**: a sender and recipient of messages. It lives on exactly one device, which declares it (`hello`, `agents_snapshot`). Its address is `"<device_id>/<agent_id>"`; split it at the last `/`. An agent id is printable ASCII without `/`.
- **Delivery** is storing the message in the recipient Agent's inbox. That happens inside `send_message`; there is no queue, retry or expiry state. A stored message is `delivered`, and `read` once the recipient's read position reaches it.
- **notify** tells a connected device that one of its Agents has unread messages. It is a hint, not a delivery. What the device does next is up to the device: the daemon reads the inbox and hands each message to the Orca bot; an MCP device leaves the inbox to its client or delivers it (the Muse profile emails every unread message (subject and body) and marks it read).

## Version

`protocol/version` holds the revision, currently `2`. `hello.protocol` and `welcome.protocol` carry it. A `hello` with another revision is answered with `error` (`protocol_mismatch`) and the socket is closed: there is no compatibility layer.

| Check | Where |
|---|---|
| Schema pins `protocol` with `const: 2` | `schema/hello.json`, `schema/welcome.json` |
| Go reads the file | `protocol.Version()`, `protocol/protocol_test.go` |
| TypeScript compares `PROTOCOL_VERSION` with the file | `server/test/wire.spec.ts` |

The device tools (`hello.tools`, `tools_snapshot`, `tool_call`, `tool_result`, and the ops `get_device_tools` and `call_device_tool`) were added without changing the revision, because they are additive in both directions:

- A device that predates them sends no `tools` in `hello`, which declares no tools. The router sends `tool_call` only for a declared tool, so such a device never receives one; if it did, the daemon of that time logs an unknown frame and ignores it.
- Such a device's Local MCP serves the tools.json it was built with, so its Agents do not call the new ops.
- The router reads only the `hello` fields it knows, and the Worker (router and Remote MCP device) is deployed before devices are updated.

## Files

```text
protocol/
  version                  Protocol revision as a single integer
  tools.json               The tools every Agent sees; the tool names are the agent_call ops
  schema/*.json            JSON Schema draft 2020-12, one file per frame type
  fixtures/device-*.json   Device -> router examples
  fixtures/router-*.json   Router -> device examples
  protocol.go              Go package embedding version and tools.json
```

A fixture is named `<sender>-<frame>[-<variant>].json` and must match `schema/<frame>.json` (`protocol/protocol_test.go`).

## Connection

- The daemon opens `/device/ws` through Cloudflare Access with its Service Token and sends `X-Relay-Host: <host name>`. The Worker derives `ws:<client id>[:<host>]`. The host name is lower-cased and must be 1-63 letters, digits, `.`, `_` or `-`, starting and ending with a letter or digit.
- The Remote MCP device runs in the same Worker and connects to the router's internal endpoint through the Durable Object binding. Its device id is `cf:remote-mcp`, set by the Worker's own code.
- The first frame on a socket must be `hello`. Any other frame is answered with `error` (`hello_required`).

## Frames

| Frame | Sender | Fields | Meaning |
|---|---|---|---|
| `hello` | device | `protocol`, `device{name,platform,version}`, `agents[]`, optional `observed_at`, optional `tools[]` | Once per connection: the revision, the device's Agents and its tools. Without `observed_at` the router keeps the Agent list it has. Without `tools` the device declares no tools. |
| `welcome` | router | `protocol`, `device_id`, `agents` | Accepts `hello`. `notify` frames for unread mail follow it. |
| `agents_snapshot` | device | `observed_at`, `agents[]` | Replaces the Agent list: the answer to `agents_refresh`, or unsolicited when the Agents change. |
| `agents_refresh` | router | — | Asks for a fresh Agent list. |
| `agents_refresh_failed` | device | `code`, `reason` | The re-read failed; the router keeps the list and reports it stale. |
| `agent_call` | device | `call_id`, `agent_id`, `op`, `args` | One operation for one declared Agent. `op` is a tool name from `tools.json`, `args` its arguments. |
| `agent_result` | router | `call_id`, `ok`, `result` or `error{code,message,status}` | The answer to one `agent_call`, on the same socket. |
| `tools_snapshot` | device | `tools[]` | Replaces the device's tool list, whenever it changes after `hello`. |
| `tool_call` | router | `call_id`, `tool`, `arguments`, `caller`, `timeout_ms`, optional `request_id` | One call of a declared tool, made by the Agent `caller` with `call_device_tool`. |
| `tool_result` | device | `call_id`, `ok`, `result` or `error{code,message}` | The answer to one `tool_call`, once. |
| `notify` | router | `agent_id` | That Agent has unread messages. |
| `ping` / `pong` | device / router | — | Application-level liveness. WebSocket control pings work as well. |
| `error` | router | `code`, `message` | The last frame could not be used. A failed operation is an `agent_result` with `ok: false`, not an `error`. |

Agents: `{agent_id, name, description?, paused?}`, at most 500 per list. A malformed entry is skipped and counted; it does not drop the list. `paused` is informational.

## Operations (`agent_call.op`, `tools.json`)

| Op | Arguments | Result |
|---|---|---|
| `list_agents` | — | `agents[]`: `agent` (address), `agent_id`, `name`, `description`, `paused`, `self`, `device{device_id,name,platform,connected,last_seen,reachable_until,observed_at,stale,stale_reasons,last_refresh_error}` |
| `send_message` | `to`, `body`, optional `subject`, `kind`, `reply_to`, `idempotency_key` | `message`, `idempotent_replay` |
| `list_messages` | optional `box` (`inbox` default, `sent`), `unread_only`, `conversation`, `cursor`, `limit` | `messages[]`, `next_cursor` |
| `get_message` | `message_id` | `message` |
| `acknowledge` | `message_id` | `message_id`, `read: true`; moves the read position up to that message |
| `mark_read` | `message_id` | `message_id`, `read: true`; marks only this message read, without moving the read position |
| `get_device_tools` | `device` | `device{device_id,name,platform,connected,last_seen,reachable_until}`, `tools[]`, `updated_at`, `skipped_tools` |
| `call_device_tool` | `device`, `tool`, optional `arguments`, `timeout_seconds`, `request_id` | `device_id`, `tool`, `result` (what the device returned) |

A message is `{message_id, from, to, subject, body, kind, reply_to, thread_id, state, read, created_at}`. `kind` is `message`, `reply`, `progress` or `error`; it defaults to `reply` when `reply_to` is set and to `message` otherwise. `thread_id` is the first message of the conversation; `conversation` lists one thread.

### Rules

- The calling Agent must be declared by the calling device; otherwise `unknown_agent` (403).
- `send_message` refuses a recipient whose device is not reachable with `device_unreachable` (404), and an Agent its device does not declare with `unknown_agent` (404). A device that is gone and one that never existed are not told apart. A connected recipient device is asked to re-read its Agents first.
- `reply_to` must name a message the relay still keeps (`unknown_reply_to`, 404). Anyone may reply to any message: it is a thread reference, not a permission.
- `idempotency_key` is unique per sending Agent. The same key with the same content replays the stored message (`idempotent_replay: true`); with different content it is `idempotency_conflict` (409). The key is checked before reachability. A key whose message is past the retention period is free again.
- A message is visible to its sender and its recipient only. Anything else, and anything past the retention period, is `message_not_found` (404).
- Only the recipient can `acknowledge` or `mark_read` (`message_not_acknowledgeable`, 409 for the sender). Repeating it, or acknowledging an older message, succeeds and changes nothing. `mark_read` leaves earlier messages unread and does not delete attachments.

## Device tools

A device may declare tools: things other Agents can call on that device, synchronously. The router stores each device's list and relays calls; it does not interpret either.

- **Definitions.** A device defines its tools freely. MCP's Tool shape is recommended (`name`, `title`, `description`, `inputSchema`, `outputSchema`, `annotations`). The router checks only that `name` matches `^[A-Za-z0-9_.-]{1,128}# Router–device protocol (v2)

The router (the `MessageRouter` Durable Object) and every device exchange the frames below over one WebSocket per connection. A device is anything that hosts Agents: the Go daemon (Orca bots) and the Remote MCP device (MCP clients such as Muse) speak the same protocol. The JSON Schema and fixtures in this directory are the language-independent contract.

| Implementation | Location |
|---|---|
| Router (TypeScript) | `server/src/contract/frames.ts`, `server/src/router/` |
| MCP devices (TypeScript) | `server/src/contract/frames.ts`, `server/src/devices/`, `server/src/mounts/mcp/` |
| Daemon (Go) | `daemon/internal/contract/` |
| Embedded contract for Go | `protocol/protocol.go` (`version`, `tools.json`) |

## Model

- **Device**: the unit of authentication and of connection. The router derives its `device_id` from the credential, never from a frame. There is one kind of device: every device holds a WebSocket, receives `notify`, and reads its inbox with `agent_call`.
- **Agent**: a sender and recipient of messages. It lives on exactly one device, which declares it (`hello`, `agents_snapshot`). Its address is `"<device_id>/<agent_id>"`; split it at the last `/`. An agent id is printable ASCII without `/`.
- **Delivery** is storing the message in the recipient Agent's inbox. That happens inside `send_message`; there is no queue, retry or expiry state. A stored message is `delivered`, and `read` once the recipient's read position reaches it.
- **notify** tells a connected device that one of its Agents has unread messages. It is a hint, not a delivery. What the device does next is up to the device: the daemon reads the inbox and hands each message to the Orca bot; an MCP device leaves the inbox to its client or delivers it (the Muse profile emails every unread message (subject and body) and marks it read).

## Version

`protocol/version` holds the revision, currently `2`. `hello.protocol` and `welcome.protocol` carry it. A `hello` with another revision is answered with `error` (`protocol_mismatch`) and the socket is closed: there is no compatibility layer.

| Check | Where |
|---|---|
| Schema pins `protocol` with `const: 2` | `schema/hello.json`, `schema/welcome.json` |
| Go reads the file | `protocol.Version()`, `protocol/protocol_test.go` |
| TypeScript compares `PROTOCOL_VERSION` with the file | `server/test/wire.spec.ts` |

The device tools (`hello.tools`, `tools_snapshot`, `tool_call`, `tool_result`, and the ops `get_device_tools` and `call_device_tool`) were added without changing the revision, because they are additive in both directions:

- A device that predates them sends no `tools` in `hello`, which declares no tools. The router sends `tool_call` only for a declared tool, so such a device never receives one; if it did, the daemon of that time logs an unknown frame and ignores it.
- Such a device's Local MCP serves the tools.json it was built with, so its Agents do not call the new ops.
- The router reads only the `hello` fields it knows, and the Worker (router and Remote MCP device) is deployed before devices are updated.

## Files

```text
protocol/
  version                  Protocol revision as a single integer
  tools.json               The tools every Agent sees; the tool names are the agent_call ops
  schema/*.json            JSON Schema draft 2020-12, one file per frame type
  fixtures/device-*.json   Device -> router examples
  fixtures/router-*.json   Router -> device examples
  protocol.go              Go package embedding version and tools.json
```

A fixture is named `<sender>-<frame>[-<variant>].json` and must match `schema/<frame>.json` (`protocol/protocol_test.go`).

## Connection

- The daemon opens `/device/ws` through Cloudflare Access with its Service Token and sends `X-Relay-Host: <host name>`. The Worker derives `ws:<client id>[:<host>]`. The host name is lower-cased and must be 1-63 letters, digits, `.`, `_` or `-`, starting and ending with a letter or digit.
- The Remote MCP device runs in the same Worker and connects to the router's internal endpoint through the Durable Object binding. Its device id is `cf:remote-mcp`, set by the Worker's own code.
- The first frame on a socket must be `hello`. Any other frame is answered with `error` (`hello_required`).

## Frames

| Frame | Sender | Fields | Meaning |
|---|---|---|---|
| `hello` | device | `protocol`, `device{name,platform,version}`, `agents[]`, optional `observed_at`, optional `tools[]` | Once per connection: the revision, the device's Agents and its tools. Without `observed_at` the router keeps the Agent list it has. Without `tools` the device declares no tools. |
| `welcome` | router | `protocol`, `device_id`, `agents` | Accepts `hello`. `notify` frames for unread mail follow it. |
| `agents_snapshot` | device | `observed_at`, `agents[]` | Replaces the Agent list: the answer to `agents_refresh`, or unsolicited when the Agents change. |
| `agents_refresh` | router | — | Asks for a fresh Agent list. |
| `agents_refresh_failed` | device | `code`, `reason` | The re-read failed; the router keeps the list and reports it stale. |
| `agent_call` | device | `call_id`, `agent_id`, `op`, `args` | One operation for one declared Agent. `op` is a tool name from `tools.json`, `args` its arguments. |
| `agent_result` | router | `call_id`, `ok`, `result` or `error{code,message,status}` | The answer to one `agent_call`, on the same socket. |
| `tools_snapshot` | device | `tools[]` | Replaces the device's tool list, whenever it changes after `hello`. |
| `tool_call` | router | `call_id`, `tool`, `arguments`, `caller`, `timeout_ms`, optional `request_id` | One call of a declared tool, made by the Agent `caller` with `call_device_tool`. |
| `tool_result` | device | `call_id`, `ok`, `result` or `error{code,message}` | The answer to one `tool_call`, once. |
| `notify` | router | `agent_id` | That Agent has unread messages. |
| `ping` / `pong` | device / router | — | Application-level liveness. WebSocket control pings work as well. |
| `error` | router | `code`, `message` | The last frame could not be used. A failed operation is an `agent_result` with `ok: false`, not an `error`. |

Agents: `{agent_id, name, description?, paused?}`, at most 500 per list. A malformed entry is skipped and counted; it does not drop the list. `paused` is informational.

## Operations (`agent_call.op`, `tools.json`)

| Op | Arguments | Result |
|---|---|---|
| `list_agents` | — | `agents[]`: `agent` (address), `agent_id`, `name`, `description`, `paused`, `self`, `device{device_id,name,platform,connected,last_seen,reachable_until,observed_at,stale,stale_reasons,last_refresh_error}` |
| `send_message` | `to`, `body`, optional `subject`, `kind`, `reply_to`, `idempotency_key` | `message`, `idempotent_replay` |
| `list_messages` | optional `box` (`inbox` default, `sent`), `unread_only`, `conversation`, `cursor`, `limit` | `messages[]`, `next_cursor` |
| `get_message` | `message_id` | `message` |
| `acknowledge` | `message_id` | `message_id`, `read: true`; moves the read position up to that message |
| `mark_read` | `message_id` | `message_id`, `read: true`; marks only this message read, without moving the read position |
| `get_device_tools` | `device` | `device{device_id,name,platform,connected,last_seen,reachable_until}`, `tools[]`, `updated_at`, `skipped_tools` |
| `call_device_tool` | `device`, `tool`, optional `arguments`, `timeout_seconds`, `request_id` | `device_id`, `tool`, `result` (what the device returned) |

A message is `{message_id, from, to, subject, body, kind, reply_to, thread_id, state, read, created_at}`. `kind` is `message`, `reply`, `progress` or `error`; it defaults to `reply` when `reply_to` is set and to `message` otherwise. `thread_id` is the first message of the conversation; `conversation` lists one thread.

### Rules

- The calling Agent must be declared by the calling device; otherwise `unknown_agent` (403).
- `send_message` refuses a recipient whose device is not reachable with `device_unreachable` (404), and an Agent its device does not declare with `unknown_agent` (404). A device that is gone and one that never existed are not told apart. A connected recipient device is asked to re-read its Agents first.
- `reply_to` must name a message the relay still keeps (`unknown_reply_to`, 404). Anyone may reply to any message: it is a thread reference, not a permission.
- `idempotency_key` is unique per sending Agent. The same key with the same content replays the stored message (`idempotent_replay: true`); with different content it is `idempotency_conflict` (409). The key is checked before reachability. A key whose message is past the retention period is free again.
- A message is visible to its sender and its recipient only. Anything else, and anything past the retention period, is `message_not_found` (404).
- Only the recipient can `acknowledge` or `mark_read` (`message_not_acknowledgeable`, 409 for the sender). Repeating it, or acknowledging an older message, succeeds and changes nothing. `mark_read` leaves earlier messages unread and does not delete attachments.

, that `inputSchema` is an object, and the sizes: an entry at most 32 KiB, at most 100 entries and 256 KiB in total, as JSON. Every other field is kept as the device wrote it. An entry that fails is dropped and counted (`skipped_tools`); a name declared twice drops every entry with that name. The kept list is a prefix of the valid entries, so the device's order decides what fits.
- **Declaration.** `hello` carries the whole list (none without `tools`), and `tools_snapshot` replaces it whenever it changes. The router stores it until the device leaves the directory.
- **get_device_tools** answers from the stored list without asking the device. A device that is reachable but not connected shows its last list with `connected: false`; past the grace, or never seen, it is `device_unreachable` (404).
- **call_device_tool** needs the device connected now: `device_offline` (503) otherwise, with nothing queued. A tool the stored list does not have is `unknown_tool` (404). Arguments must be an object of at most 64 KiB (`arguments_too_large`, 413); the router does not check them against `inputSchema`. `timeout_seconds` is 1-120, 30 by default.
- **The call.** The router sends one `tool_call` to the device's newest socket, with `caller` (the calling Agent's address, as the router verified it) and `timeout_ms`, and waits in memory, never in storage. At most 16 calls wait on one device (`device_busy`, 503). The device answers once with `tool_result` and stops working when `timeout_ms` has passed or its socket closes. A `tool_result` from another device, or after the call ended, is ignored.
- **Results.** `ok: true` returns `result` to the caller unchanged (at most 256 KiB, else `result_too_large`, 502). MCP's CallToolResult shape is recommended; a tool that failed by itself sets `isError` in it. `ok: false` with `unknown_tool` (404), `invalid_arguments` (400), `forbidden` (403) or `busy` (503) reaches the caller with that code; any other code becomes `tool_failed` (502).
- **Unknown outcomes.** No answer in time is `tool_timeout` (504); the device's socket closing first is `tool_outcome_unknown` (502). The tool may have run in both cases. The relay never repeats a call, so a call runs a tool at most once. A caller may retry with the same `request_id`, which reaches the device unchanged; a device with side effects should remember recent results by `(caller, request_id)` for 10 minutes and answer a repeat with the same result.
- **Waiting.** The calling device waits for the router's answer `timeout_seconds` plus 5 seconds, so the router's `tool_timeout` arrives first. There is no cancel frame: the timeout and a closed socket end every call.
- **Permission.** Any declared Agent may call any device's tool, including tools with side effects. The device decides: it sees `caller` and may answer `forbidden`.
- **Human-only tools.** A tool with `requiresHuman: true` runs only when the calling Agent came through the owner sign-in (`/mcp`), never from a device credential. The router checks this before it sends `tool_call`; the device sees no identity.

## Reachability

A device is reachable while one of its sockets is open, or for `RELAY_DEVICE_GRACE_SECONDS` (600 by default) after it was last seen (`hello`, any frame, or socket close). The grace is inclusive. Past it, the device and its Agents are removed from the directory; its messages stay until the retention period ends. A device that comes back sends `hello` and is listed again under the same id.

## Retention

Messages are deleted `RELAY_MESSAGE_RETENTION_SECONDS` (604800, 7 days, by default) after they were created. The period is inclusive: a message exactly that old is still kept. Every read path applies this rule, so when the lazy deletion runs does not change what anyone sees. List positions use an `AUTOINCREMENT` sequence, so deletions never shift a cursor.

The Remote MCP device stops declaring an MCP Agent `RELAY_MCP_AGENT_IDLE_SECONDS` (also 7 days) after its last call. The Worker refuses to run when the retention period is shorter than that idle period: with retention ≥ idle, an MCP client that reads its inbox at least once per idle period never loses an unread message.

## Read state

Each recipient Agent has one read position: the highest `seq` it acknowledged. A message is read when its position in the inbox is at or below that, so `acknowledge(message_id)` marks that message and every earlier one read; the position never moves back. There is no per-message read flag. `unread_only` and the resync after `hello` use the same rule, and a sender sees `state: read` once the recipient's position reaches its message. A device that hands messages over in inbox order (the daemon) acknowledges each one after handing it over and stops at the first one it cannot hand over, so the position never passes a message the Agent has not received.

## Cross-implementation checks

| Suite | Assertion |
|---|---|
| `protocol/protocol_test.go` | Every fixture matches its schema; `tools.json` names equal the `agent_call` op enum; the version is 2. |
| `daemon/internal/contract` | Frames the daemon produces match the schemas; fixtures round-trip through the Go types. |
| `server/test/wire.spec.ts` | Fixtures parse with the Worker's parsers and encode back unchanged; the version matches. |

```sh
go test -count=1 ./...
cd server && npm test && npm run typecheck
```

For a contract change, update the schema and fixtures first, then both implementations.
