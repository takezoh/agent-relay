# Router–device protocol (v2)

The router (the `MessageRouter` Durable Object) and every device exchange the frames below over one WebSocket per connection. A device is anything that hosts Agents: the Go daemon (Orca bots) and the Remote MCP device (MCP clients such as Muse) speak the same protocol. The JSON Schema and fixtures in this directory are the language-independent contract.

| Implementation | Location |
|---|---|
| Router (TypeScript) | `server/src/wire.ts`, `server/src/router/` |
| Remote MCP device (TypeScript) | `server/src/wire.ts`, `server/src/remote-mcp/` |
| Daemon (Go) | `daemon/internal/wire/` |
| Embedded contract for Go | `protocol/protocol.go` (`version`, `tools.json`) |

`v1/` holds the previous revision until the daemon moves to v2; it is deleted then.

## Model

- **Device**: the unit of authentication and of connection. The router derives its `device_id` from the credential, never from a frame. There is one kind of device: every device holds a WebSocket, receives `notify`, and reads its inbox with `agent_call`.
- **Agent**: a sender and recipient of messages. It lives on exactly one device, which declares it (`hello`, `agents_snapshot`). Its address is `"<device_id>/<agent_id>"`; split it at the last `/`. An agent id is printable ASCII without `/`.
- **Delivery** is storing the message in the recipient Agent's inbox. That happens inside `send_message`; there is no queue, retry or expiry state. A stored message is `delivered`, and `read` once the recipient's read position reaches it.
- **notify** tells a connected device that one of its Agents has unread messages. It is a hint, not a delivery. What the device does next is up to the device: the daemon reads the inbox and hands each message to the Orca bot; the Remote MCP device does nothing, because its MCP client reads the inbox itself.

## Version

`protocol/version` holds the revision, currently `2`. `hello.protocol` and `welcome.protocol` carry it. A `hello` with another revision is answered with `error` (`protocol_mismatch`) and the socket is closed: there is no compatibility layer.

| Check | Where |
|---|---|
| Schema pins `protocol` with `const: 2` | `schema/hello.json`, `schema/welcome.json` |
| Go reads the file | `protocol.Version()`, `protocol/protocol_test.go` |
| TypeScript compares `PROTOCOL_VERSION` with the file | `server/test/wire.spec.ts` |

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

- The daemon opens `/ws/device` through Cloudflare Access with its Service Token and sends `X-Relay-Host: <host name>`. The Worker derives `ws:<client id>[:<host>]`. The host name is lower-cased and must be 1-63 letters, digits, `.`, `_` or `-`, starting and ending with a letter or digit.
- The Remote MCP device runs in the same Worker and connects to the router's internal endpoint through the Durable Object binding. Its device id is `cf:remote-mcp`, set by the Worker's own code.
- The first frame on a socket must be `hello`. Any other frame is answered with `error` (`hello_required`).

## Frames

| Frame | Sender | Fields | Meaning |
|---|---|---|---|
| `hello` | device | `protocol`, `device{name,platform,version}`, `agents[]`, optional `observed_at` | Once per connection: the revision and the device's Agents. Without `observed_at` the router keeps the Agent list it has. |
| `welcome` | router | `protocol`, `device_id`, `agents` | Accepts `hello`. `notify` frames for unread mail follow it. |
| `agents_snapshot` | device | `observed_at`, `agents[]` | Replaces the Agent list: the answer to `agents_refresh`, or unsolicited when the Agents change. |
| `agents_refresh` | router | — | Asks for a fresh Agent list. |
| `agents_refresh_failed` | device | `code`, `reason` | The re-read failed; the router keeps the list and reports it stale. |
| `agent_call` | device | `call_id`, `agent_id`, `op`, `args` | One operation for one declared Agent. `op` is a tool name from `tools.json`, `args` its arguments. |
| `agent_result` | router | `call_id`, `ok`, `result` or `error{code,message,status}` | The answer to one `agent_call`, on the same socket. |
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

A message is `{message_id, from, to, subject, body, kind, reply_to, thread_id, state, read, created_at}`. `kind` is `message`, `reply`, `progress` or `error`; it defaults to `reply` when `reply_to` is set and to `message` otherwise. `thread_id` is the first message of the conversation; `conversation` lists one thread.

### Rules

- The calling Agent must be declared by the calling device; otherwise `unknown_agent` (403).
- `send_message` refuses a recipient whose device is not reachable with `device_unreachable` (404), and an Agent its device does not declare with `unknown_agent` (404). A device that is gone and one that never existed are not told apart. A connected recipient device is asked to re-read its Agents first.
- `reply_to` must name a message the relay still keeps (`unknown_reply_to`, 404). Anyone may reply to any message: it is a thread reference, not a permission.
- `idempotency_key` is unique per sending Agent. The same key with the same content replays the stored message (`idempotent_replay: true`); with different content it is `idempotency_conflict` (409). The key is checked before reachability. A key whose message is past the retention period is free again.
- A message is visible to its sender and its recipient only. Anything else, and anything past the retention period, is `message_not_found` (404).
- Only the recipient can `acknowledge` (`message_not_acknowledgeable`, 409 for the sender). Repeating it, or acknowledging an older message, succeeds and changes nothing.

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
| `daemon/internal/wire` | Frames the daemon produces match the schemas; fixtures round-trip through the Go types. |
| `server/test/wire.spec.ts` | Fixtures parse with the Worker's parsers and encode back unchanged; the version matches. |

```sh
go test -count=1 ./...
cd server && npm test && npm run typecheck
```

For a contract change, update the schema and fixtures first, then both implementations.
