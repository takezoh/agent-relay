# Worker–daemon wire protocol

The Go daemon and the Worker's TypeScript Durable Object exchange these frames over one WebSocket. The JSON Schema and fixtures in this directory define the language-independent contract. Go types live in `daemon/internal/wire/`. TypeScript types and the parser live in `server/src/protocol.ts`.

This document lives with the contract because it governs the current implementation. Dated verification records and design decisions live in `docs/design/`.

## Version

`protocol/version` contains the single protocol version, currently `1`.

| Consumer | Version check |
|---|---|
| Schema | Pins `hello.protocol` and `welcome.protocol` to `const: 1` |
| Daemon | Sends `wire.Version` in `hello.protocol`. `TestVersionMatchesFile` checks it against `protocol/version`. |
| Worker | `server/test/protocol.spec.ts` checks the `hello.protocol` fixture against `protocol/version`. |

Update `protocol/version` and the schema's `const` values together. The Go or TypeScript tests fail if you update only one.

The discovery frames `bots_refresh`, `bots_snapshot`, and `bots_refresh_failed` (C-3) have schemas and carry no version. `dispatch` carries its own version (C-8). The policy for rejecting incompatible versions is undecided.

## Files

```text
protocol/
  version                 Protocol version as a single integer
  schema/*.json           JSON Schema draft 2020-12. All frames use additionalProperties: false.
  fixtures/daemon-*.json  Daemon → router examples. The Worker parses them and Go validates them against the schema.
  fixtures/worker-*.json  Router → daemon examples. Go schema tests read them, and TypeScript compares the generated dispatch.
  README.md               Version, frames, and ACK semantics
```

Each fixture contains one frame as a JSON object. The `daemon-` and `worker-` prefixes identify the sender.

## Connection

The daemon opens `/ws/device` with the Service Token headers and `X-Relay-Host: <host name>`. The Worker folds the host name into the device id: `access:<client id>:<host name>` (or `stub:` in stub mode). Names are lower-cased before matching and must be 1-63 letters, digits, `.`, `_` or `-`, starting and ending with a letter or digit; anything else is refused with `400 invalid_device_host`. A daemon that sends no host name keeps the id `access:<client id>`, so older daemons still connect. The header is read only on `/ws/device`; `/mcp` ignores it. This is not a frame change, so `protocol/version` stays `1`.

## Frames

| Frame | Sender | Fields | Meaning |
|---|---|---|---|
| `hello` | daemon → router | `type`, `protocol`, `device{client_id,name,platform,daemon_version}`, `bots[{bot_id,name}]` (optional `specialty` and `paused`), optional `observed_at` | Once per connection. Carries the version, Bot snapshot, and observation time. |
| `ack` `stage=daemon` | daemon → router | `type`, `stage`, `message_id` | The daemon received the dispatch and has yet to run the CLI. |
| `ack` `stage=orca` | daemon → router | `type`, `stage`, `message_id`, `orca_message_id` (optional duplicate value in `request_id`) | Orca CLI accepted the request and returned a `messageId`. The Bot has the message. |
| `nack` | daemon → router | `type`, `message_id`, `reason`, `code` | The attempt did not confirm delivery. |
| `reply` | daemon → router | `type`, `request_id`, `orca_message_id`, `body`, `from_handle`, optional `kind` (default `reply`) | A Bot reply. `request_id` identifies the original request, which can have multiple replies. |
| `ping` | daemon → router | `type` | The router returns `pong`. The current daemon uses WebSocket control pings. |
| `welcome` | router → daemon | `type`, `protocol`, `device_id`, `queued`, `bots` | Accepts `hello` and reports the number of waiting requests. |
| `dispatch` | router → daemon | `type`, `protocol`, `expires_at`, `message{message_id,bot_id,bot_name,subject,body,reply_to,created_at}`, `attempt` | Delivers one message. `attempt` starts at 1. The daemon starts no new attempt after `expires_at`. |
| `ack_recorded` | router → daemon | `type`, `stage`, `message_id`, `state` | State after applying an ACK or NACK. |
| `pong` | router → daemon | `type` | Response to `ping`. |
| `error` | router → daemon | `type`, `code`, `message` | The preceding frame could not be applied. |
| `bots_refresh` | router → daemon | `type` | Requests a new Bot snapshot. The daemon answers with `bots_snapshot` or `bots_refresh_failed`. |
| `bots_snapshot` | daemon → router | `type`, `observed_at`, `bots[{bot_id,name}]` (optional `specialty` and `paused`) | Replaces the device's snapshot. The router also accepts unsolicited snapshots. |
| `bots_refresh_failed` | daemon → router | `type`, `code`, `reason` | Records a failed refresh and keeps the existing snapshot as stale. |

`message_id` and `request_id` start with `msg_` followed by at least 12 hexadecimal characters. See `MESSAGE_ID_PATTERN` in `server/src/core/idempotency.ts`. The daemon echoes the value it receives.

## Messages and replies

The `messages` table holds requests (`direction: "sent"`) and replies (`direction: "received"`). Each reply has its own `message_id` and row. See `reply_received (independent message)` in handoff §10 and C-5.

```text
Request msg_A (sent)                       Reply msg_B (received)   Reply msg_C (received)
  bot_id, state, attempts                    reply_to = msg_A        reply_to = msg_A
  reply_to = null (msg_X if replying)        kind = reply            kind = progress
  state: queued → dispatching                read = false            read = false
       → delivered → reply_received
```

| Column | Request (`sent`) | Reply (`received`) |
|---|---|---|
| `id` | `msg_` plus 12 hexadecimal characters | Same format. The router issues IDs independently of Orca's `messageId`. |
| `direction` | `sent` | `received` |
| `reply_to` | Optional ID of the message this request answers | Required ID of the request this reply answers |
| `kind` | `null` | `reply`, `progress`, or `error`, taken from the `reply` frame. Defaults to `reply`. |
| `body` | Request body | Reply body |
| `state` / `attempts` / `acks` | Delivery state machine described below | Stored on the original request |
| `read` | Absent. Requests have no unread state. | Starts at `false`. `acknowledge` sets it to `true`. |
| `orca_message_id` | Request ID returned by the CLI | The reply's own Orca `messageId`, when available |
| `created_at` / `updated_at` | Time of acceptance | Time of receipt |

- One request can have any number of replies with the same `reply_to`, including answers, progress updates, and errors. Later replies do not raise the old one-reply limit's `illegal_transition` error.
- The first reply moves the request to `reply_received`. Later replies leave the state as is. Read reply bodies through `list_messages` or `get_message`.
- A reply proves delivery, so `TRANSITIONS` allows requests in `unknown`, `failed`, or `expired` to move to `reply_received`. Requests in `accepted` or `queued` have not been dispatched and reject replies with `illegal_transition`.
- A reply whose `request_id` is outside the caller's visibility is rejected with `unknown_message`. The router creates no row.
- Replies must refer to existing requests. Bot-initiated notifications without `reply_to` are unsupported.

### ID resolution

The router identifies messages by the `msg_…` IDs it issues. `dispatch.message.message_id`, `ack.message_id`, `nack.message_id`, and `reply.request_id` all use relay IDs. The daemon uses Orca's `messageId` internally for correlation, and the reply frame carries the Orca ID only in `reply.orca_message_id`.

Before sending a `reply`, the daemon resolves the Orca ID from mailbox `payload.requestId` or the Bot's `reply_to` to a relay ID in the outbox. It skips unresolved replies and logs only the count. When the daemon receives an `error` frame that identifies a delivery, it marks that delivery `unknown` and logs it. A rejected reply leaves an already answered request in `reply_received`.

### `list_messages` (Remote Inbox)

The default is the Remote Inbox, which receives Bot replies. Set `direction: "sent"` to retrieve requests the device sent, as in the previous default.

| Argument | Default | Meaning |
|---|---|---|
| `direction` | `"received"` | `received` lists the Inbox. `sent` lists your requests. Other values return `invalid_direction`. |
| `unread_only` | `false` | Limits results to replies with `read = false`. Combining it with `direction: "sent"` returns `invalid_unread_only`. |
| `conversation` | None | Limits results to the thread containing the supplied message ID. A request ID and any of its reply IDs select the same thread. IDs outside the caller's visibility return `message_not_found`. |
| `cursor` | None | Use `next_cursor` from the previous page. Invalid values return `invalid_cursor`. |
| `bot_id` | None | Filters requests by Bot with `direction: "sent"`. Combining it with `received` returns `invalid_bot_id`. |
| `limit` | 20, maximum 100 | Page size |

The tool returns `messages[]` with `message_id`, `direction`, `reply_to`, `kind`, `body`, `created_at`, and `read` for each entry, plus `next_cursor`. The cursor is `null` on the last page. Requests have `kind: null` and `read: null`. Use `get_message_status` for delivery state and `get_message` for the full message.

- Pass the opaque base64url cursor through unchanged.
- Messages sort by ascending insertion order (SQLite `rowid`). Millisecond timestamps can be shared by a request and reply. Rows are never deleted, so insertion positions remain stable and page boundaries cannot skip or duplicate rows.
- A cursor from another router, a modified cursor, or a nonnumeric position returns 400 `invalid_cursor`. The router does not restart pagination.

### `acknowledge`

`acknowledge(message_id)` marks a received message as processed by setting `read: true`. See handoff §5.

- Repeating the call with the same ID succeeds and leaves the stored state as is. Both calls return `{message_id, read: true}`.
- The principal can act only on visible rows, currently those for its own device. Missing and invisible IDs return 404 `message_not_found` so the caller cannot infer whether an invisible ID exists. A request ID returns 409 `message_not_acknowledgeable`.
- `read` determines unread status independently of polling or wake-up notifications.

### `get_message` and `get_message_status`

- `get_message` returns the full message. For a reply it includes `read`, `reply_to`, `kind`, and `from_handle`. For a request it includes `state`, `attempts`, and `acks`. Replies are separate messages.
- `get_message_status` returns request delivery status, including `state`, `terminal`, `attempts`, `acks`, and `has_reply`. `has_reply` is true when at least one reply exists. A received message ID returns 409 `message_not_a_request`.

## Bot snapshot observation time

The router stores the Bot snapshot and its observation time per device in `devices.bots_observed_at`. `observed_at` is the time on the daemon clock when it finished reading `orca bot list --json`, in RFC 3339. A snapshot from the daemon's TTL cache retains its original observation time.

| Trigger | Exchange |
|---|---|
| Connection or reconnection | `hello.observed_at`. The daemon rereads `bot list` on each connection. |
| Explicit refresh | `bots_refresh`, followed by `bots_snapshot` on success or `bots_refresh_failed` on failure |

Periodic refresh is undecided. If needed, choose the refresh cadence and freshness threshold together.

The daemon reports an Orca CLI failure or timeout with `bots_refresh_failed`. The `code` is `bot_list_failed` if the CLI cannot run or exits nonzero, or `cli_timeout` if it times out. `reason` is for logging. The router records the failed refresh on the device and keeps the old snapshot marked stale.

- `observed_at` is optional. A `hello` without it leaves the stored Bot list and timestamp alone. If `bot list` fails, the daemon sends the cached snapshot with its actual observation time when available, or sends `hello` without `observed_at`. An empty list without an observation time does not erase the previous snapshot.
- The router clamps future timestamps to its current time so a daemon with a fast clock cannot keep a snapshot fresh indefinitely.
- Each observed snapshot replaces the list, removing Bots absent from the new snapshot. The daemon rereads `orca bot list` to resolve the target at delivery, so a stale snapshot cannot cause misdelivery.

## `list_bots` staleness and refresh

C-3 defines an optional `device_id` argument. `refresh` is accepted and ignored: connected devices are always re-read (see below).

- Without `device_id`, return every visible device that is connected or has a snapshot. Visibility currently covers the calling device alone. With `device_id`, return only the selected device. Invisible devices return 403 `device_not_visible`.
- Return `bots[]` entries with `device_id`, `bot_id`, `name`, `specialty`, `paused`, `observed_at`, and `stale`. Return `devices[]` entries with `device_id`, `name`, `platform`, `connected`, `connected_at`, `last_seen`, `observed_at`, `stale`, `stale_reasons`, and `last_refresh_error`. The same function builds `devices[]` for `list_devices`. Tests compare the shapes and keep `connected` and `stale` consistent.

`stale` indicates that the snapshot may no longer reflect the current Bot list. It is true if any of the following conditions apply.

| `stale_reasons` entry | Condition |
|---|---|
| `offline` | The device socket is closed. |
| `ttl_exceeded` | `now - observed_at > RELAY_BOTS_STALE_SECONDS` (default 900 seconds, or 15 minutes). |
| `refresh_failed` | The last refresh failed or the wait timed out during this call. |
| `never_observed` | There is no `observed_at` timestamp. |

- Offline devices are always stale. Connected devices can also be stale when their snapshot exceeds the TTL.
- Bot membership changes when people add or remove Bots. Since the router observes devices only on connection and explicit refresh, a short TTL would make connected devices appear stale most of the time. A 15-minute window lets a working session pick up Bot changes and lets neglected snapshots become stale within that session.
- Every `list_bots` and `list_devices` call first sends `bots_refresh` to each connected device it reports and waits up to `RELAY_BOTS_REFRESH_TIMEOUT_SECONDS` (default 5 seconds) for `bots_snapshot` or `bots_refresh_failed`. The answer replaces the stored list, so the stored list is the live one. `send_message` re-reads the target device the same way before it resolves the bot. Inventory changes in Orca are therefore visible to the next call, without a periodic refresh. `orca bot list --json` usually takes less than one second in a short-lived child process. Waiting for the daemon's full CLI timeout (`--send-timeout`, default 120 seconds) would make the MCP call unresponsive.
- A wait timeout returns `stale: true`, `refresh_failed` in `stale_reasons`, and `refresh_timeout: ...` in `last_refresh_error`. Temporary response codes are `refresh_timeout` for the wait limit, `socket_send_failed` if the request could not be written, and `device_offline` if the socket closed just before sending. Timeouts and send failures are not persisted. A late `bots_snapshot` is stored and the next call returns the new `observed_at`.
- The router persists `bots_refresh_failed` on the device and reports `stale: true` until the next successful observation.

## Device presence (grace period)

A device row is a device only while it is live. This one rule lives in `server/src/core/presence.ts` (`isDeviceLive`), and `list_devices`, `list_bots`, `send_message` and the sweep all call it.

- A connected device is always live.
- An offline device is live for `RELAY_DEVICE_GRACE_SECONDS` (default 600 seconds, 10 minutes) after `last_seen` (its last hello, socket close, or MCP call). The grace is inclusive.
- Past the grace, the device row and its bot list are deleted. The sweep runs lazily at the start of each `/mcp` call, and never deletes a connected device.
- Inside the grace, an offline device is listed with `stale: true` and `offline`, and its bots are listed and sendable. Past it, the device is not listed, `list_bots` returns no bots for it, and `send_message` is refused with `device_not_live` (404).
- A device that reconnects inside the grace keeps its row and is listed again at once. One that reconnects after the grace is recorded anew from its hello.
- There is no deregistration tool. Removal is the grace expiring.
- Tests in `server/test/discovery.spec.ts` cover “never reports an offline device's snapshot as fresh (C-3)”, “reports stale when the re-read fails, and remembers the failure”, and “answers stale when the re-read does not arrive within the limit”. Go's `TestBotsRefreshAnswersWithASnapshotOrAFailure` checks that the daemon always answers.

## ACK stages

The protocol distinguishes three acknowledgments. The router acknowledges receipt in the `send_message` response after persisting the row. The daemon sends the other two as frames with a required `stage`.

| `stage` | Meaning | Router state |
|---|---|---|
| `daemon` | The daemon received the dispatch and started the attempt. The CLI has yet to run. | Remains `dispatching` and records `acks.daemon_at`. |
| `orca` | `orca orchestration send` returned a `messageId`. The Bot has the message and may still be processing it. | Moves to `delivered` and records `orca_message_id` and `acks.orca_at`. |

- Send `stage=daemon` before launching the CLI and `stage=orca` after receiving its result, on the same socket. A second `daemon` ACK after either stage raises `error` with `illegal_transition`.
- If a disconnect prevents sending `stage=daemon`, abort the attempt before running the CLI to avoid duplicate delivery. The Worker row stays `dispatching`.
- If the CLI fails immediately, send `stage=daemon` followed by `nack`. Omit `stage=orca`.
- The daemon persists the outbox at the end of the attempt. `stage=daemon` acknowledges earlier receipt.
- The router rejects an ACK missing `stage` with `bad_frame`. An older daemon omitted `stage`, so every live ACK was rejected. It recorded `delivered` locally while the Worker remained `dispatching` until the TTL moved the request to `expired` (C-1).

## Dispatch version and expiration

C-8 puts `protocol` and `expires_at` at the top level of `dispatch`, alongside `attempt`.

| Field | Value | Meaning |
|---|---|---|
| `protocol` | Same as `protocol/version` (currently `1`) | Version used to write the frame. The schema fixes it with `const`. |
| `expires_at` | RFC 3339 | Message deadline, calculated as `created_at` + `RELAY_TTL_SECONDS`. |

- The router includes both required fields when sending a `queued` row. It moves rows past the deadline to `expired` without dispatching them.
- The daemon starts no new attempt after `expires_at`. It sends `nack` with `code: dispatch_expired`, without running the CLI or writing to the outbox.
- If the outbox already holds `delivered` or `reply_received`, the daemon repeats the `stage=orca` ACK even after expiration. The deadline applies only to new attempts. A retransmission after ACK loss can take this path.
- Missing or invalid `expires_at` yields an `invalid_frame` NACK. The relay is undeployed and has no older sender to support.
- The daemon currently reads `protocol` without validating it. Rejection of incompatible versions is undecided. `hello` and `welcome` also exchange versions.

## ACK loss and stuck dispatches

C-7 uses the alarm to recover any `dispatch` that receives neither ACK nor NACK.

- Recovery applies to rows still in `dispatching` whose `updated_at` is at least `RELAY_ACK_TIMEOUT_SECONDS` old (default 300 seconds). A `stage=daemon` ACK updates `updated_at` and restarts the timeout from daemon receipt.
- If attempts remain, the alarm moves the row to `queued` and resends it in the same alarm, incrementing `attempt`. At `RELAY_MAX_ATTEMPTS`, it marks the outcome `unknown`.
- Retransmissions carry the same `message_id`, which the daemon uses as its outbox key. If an ACK is lost after the CLI succeeds, the outbox has `delivered` and the daemon returns only the `stage=orca` ACK on retransmission. `TestRedispatchAfterLostAckSendsOnceAndAcksTwice` covers the daemon. `server/test/recovery.spec.ts` covers “re-queues and re-sends a dispatching message that never got an ack” and “stops at RELAY_MAX_ATTEMPTS and leaves the unacked message unknown”.
- Set the ACK timeout longer than the daemon's `--send-timeout` (default 120 seconds). Otherwise the router can resend while the CLI is still running. The daemon rejects the overlapping attempt with an `in_flight` NACK, which avoids duplicate delivery but consumes an attempt.
- The alarm expires rows first, recovers lost ACKs second, and dispatches `queued` rows last.

## Failure states

These states map the error paths from handoff §10 to the Worker.

| Term | Worker representation | Meaning |
|---|---|---|
| `retryable` | `queued` with `last_error` | Delivery did not occur and another attempt may succeed. |
| `unknown` | State `unknown` | Delivery might have occurred. The router stops automatic retries. |
| `failed` | State `failed` | Delivery cannot succeed or reached the attempt limit. |
| `expired` | State `expired` | The deadline (`expires_at` or TTL) passed. |

`get_message_status` already returns `queued` and `last_error` together. A separate `retryable` state would duplicate the representation in `TRANSITIONS` and the SQL state list.

`unknown` is a state because delivery uncertainty differs from definite failure or expiration and must be machine-readable. A reply proves delivery, so the only transition out of `unknown` is to `reply_received`.

### Worker handling of `nack.code`

A `nack` carries a human-readable `reason` and a stable `code`. The Worker decides the transition using `code` and stores `reason` in `last_error`.

| `code` | Classification | Worker transition |
|---|---|---|
| `unknown_outcome` | `unknown` | `dispatching -> unknown`, with no retry |
| `dispatch_expired` | `expired` | `dispatching -> expired`, with no retry |
| Any other code, such as `in_flight`, `bot_not_found`, `bot_list_failed`, `busy`, `cli_start_failed`, `empty_body`, `invalid_frame`, `internal_error`, or an Orca error code | `retryable` | `queued` if `attempts < RELAY_MAX_ATTEMPTS`, otherwise `failed` |

The schema requires `code`. The Worker rejects a NACK missing it with `bad_frame`.

## Bot `paused` status

The Worker stores optional `paused` values from `hello.bots[]` and returns them in `list_bots` (C-14). Orca wakes a paused Bot on delivery (design finding F8). Clients can use `paused` to display whether a Bot is active. Delivery eligibility is independent of this field.

## Local MCP `send_message` reply kinds

| `kind` | Meaning |
|---|---|
| `reply` | Answer to the request. This is the default. |
| `progress` | Progress update |
| `error` | Failure report |

Local MCP accepts the pre-Step 8 spelling `answer` as an alias for `reply` and records `reply`. Other values return tool `isError` before reaching the dispatcher. The daemon sends only normalized values in the optional `kind` of the `reply` frame. The router stores the kind on the reply, defaults an omitted kind to `reply`, and rejects other values with `bad_frame` (C-12).

## Orca CLI `--type`

The daemon passes `AGENT_RELAY_SEND_TYPE` (`--send-type`, default `question`) through to `orca orchestration send --type` and includes the same value in dry-run arguments. Operators can choose `question` for a request or `handoff` for a handoff. Orca interprets the value.

## Cross-implementation checks

| Test suite | Location | Assertion |
|---|---|---|
| Go | `daemon/internal/wire/schema_test.go` | Generated `hello`, `ack` (both stages), `nack`, and `reply` match `protocol/schema`. `daemon-*.json` round-trips through the Go types without unknown fields. |
| Go | `TestRouterFixturesMatchSchema` and `TestDispatchFixtureCarriesVersionAndExpiry` in `daemon/internal/wire/schema_test.go` | `worker-*.json` matches the schemas and `wire.Inbound` reads `protocol`, `expires_at`, and `attempt` from `dispatch`. |
| Go | `TestExpiredDispatchStartsNoAttempt` and related tests in `daemon/internal/dispatch/dispatch_test.go` | Use `worker-dispatch.json` as a dispatch frame to check expiration rejection and idempotency. |
| TypeScript | `server/test/protocol.spec.ts` | `daemon-*.json` passes `parseDaemonFrame`. ACK frames require `stage` and missing it returns `bad_frame`. |
| TypeScript | “router frames from protocol/fixtures” in `server/test/protocol.spec.ts` | `buildDispatchFrame` matches `worker-dispatch.json`. |
| TypeScript | “reads a nack and a reply” in `server/test/protocol.spec.ts` | `daemon-reply.json` and `daemon-reply-progress.json` parse with `kind`. Unknown kinds return `bad_frame`. |
| TypeScript | `server/test/inbox.spec.ts` | Independent replies, multiple replies per request, cursor pagination, `unread_only`, and `acknowledge` idempotency and authorization. |
| Go | `TestOneRequestTakesSeveralReplies` and `TestPollRepliesRecordsAndReports` in `daemon/internal/dispatch/dispatch_test.go` | Two or more replies to one `reply_to` become separate `reply` frames. The mailbox deduplicates by mail ID. |
| Go | `TestAcceptedReplyBecomesItsOwnFrame` in `daemon/cmd/relayd/main_test.go` | A Local MCP `send_message` reply reaches the router in its own frame. Repeating the same call yields no extra frame. |

```sh
go test -count=1 ./...
cd server && npm test && npm run typecheck
```

For contract changes, update the schema, fixtures, and both implementations in that order, then run both commands. The checks fail if only one implementation changes.

## Follow-up work from Step 8

Remote principal and device authorization separation (Phase 3, currently device principal only), rejection of incompatible protocol versions, and Bot-initiated messages without `reply_to` are separate changes. Update the schema first, then both implementations.

Periodic refresh is undecided. Currently the daemon refreshes on connection and on explicit requests. If periodic refresh is added, define its relationship to the stale TTL first and reuse `bots_refresh` in place of recurring `sayHello`-style frames.
