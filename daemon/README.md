# relayd, the local Go daemon

Run one `relayd` process per device. It connects to the Worker over WSS, turns each `dispatch` into an `orca orchestration send` call, and accepts Bot replies through the loopback MCP tool `send_message`. The daemon uses no LLM.

- `docs/design/design-20261206-muse-bridge.md` records delivery and reply correlation (F2, F4, F9), destination resolution, and designs to avoid.
- `docs/design/design-20261206-tech-selection.md` records the decision to use Go.
- `docs/design/verify-20261206-local-mcp.md` records Bot calls to Go MCP and stdio pitfalls.

This directory replaces the Node prototype. The replacement was neither deployed nor pushed. Work on it did not issue or store live Service Tokens, connect to Cloudflare, or deliver to other Bots.

## Components

```text
go.mod at repository root   github.com/takezoh/agent-relay, Go 1.26
adapters/orca/              OrcaCliAdapter handles environment cleanup, --from, --on resolution, and failure classification.
daemon/
  cmd/relayd/main.go        Subcommands: run / inventory / doctor / version
  cmd/relayd/run.go         Wiring: config → outbox → DeliveryPort → resolver → engine → local MCP → wss
  cmd/relayd/tools.go       Idempotent tool registration owned by the daemon
  cmd/relayd/inventory.go   Displays orca bot list --json
  cmd/relayd/doctor.go      Checks configuration and CLI connectivity without sending
  internal/config/          Reads and validates configuration. Secret values stay out of output.
  internal/wss/             Long-running WebSocket client with reconnection and heartbeats
  internal/localmcp/        Streamable HTTP MCP server on 127.0.0.1 (send_message)
  internal/relay/           Daemon loop and ports (DeliveryPort / ReplyPort / TransportPort / StatePort / Clock)
  internal/dispatch/        State machine, file-backed outbox, reply recording, and cross-path deduplication
  internal/device/          Bot snapshot with TTL and destination resolution at delivery
  internal/wire/            Worker frame types defined by the protocol/ contract
```

The two direct dependencies are `github.com/modelcontextprotocol/go-sdk` for MCP and `github.com/coder/websocket` for WebSocket. TLS uses the standard library. The build produces one binary, about 14 MB on linux/amd64. A single command cross-compiles it for windows/amd64.

## Configuration

Flags take precedence over environment variables. If both are absent, the default applies. `run` and `doctor` read the same configuration.

| Flag | Environment variable | Meaning | Default |
|---|---|---|---|
| `--url` | `AGENT_RELAY_WS_URL` | Worker's `/ws/device` URL. Use `wss://`, or `ws://` for a local Worker. | Required |
| `--device-name` | `AGENT_RELAY_DEVICE_NAME` | Device display name | Hostname |
| `--token-file` | `AGENT_RELAY_TOKEN_FILE` | Service Token JSON file with mode 0600 | None |
| None | `AGENT_RELAY_CLIENT_ID` / `AGENT_RELAY_CLIENT_SECRET` | Service Token supplied through the environment | None |
| `--state-dir` | `AGENT_RELAY_STATE_DIR` | Outbox and loopback token location | `os.UserConfigDir()/agent-relay` |
| `--orca` | `ORCA_BIN` | Orca CLI executable | `orca` |
| `--orca-on` | `AGENT_RELAY_ORCA_ON` | Orca server hosting the Bot, passed to `orca orchestration send --on`. If empty, resolve it automatically. | None |
| `--self-bot-id` | `AGENT_RELAY_SELF_BOT_ID` | UUID of the device's own Bot. Adds `--chat new` for a matching destination. | None |
| `--orca-from` | `AGENT_RELAY_ORCA_FROM` | Orca handle passed to `--from` at delivery | None |
| `--orca-mailbox` | `AGENT_RELAY_ORCA_MAILBOX` | Orca terminal handle to poll for fallback replies | None |
| `--sanitize-orca-env` | None | Remove inherited session variables from Orca CLI child processes | off |
| `--mcp-addr` | `AGENT_RELAY_MCP_ADDR` | Local MCP listen address, limited to loopback | `127.0.0.1:8765` |
| `--tool-name` | `AGENT_RELAY_MCP_TOOL_NAME` | MCP server name to register with Bots. Hyphens are disallowed. | `agent_relay` |
| `--send-type` | `AGENT_RELAY_SEND_TYPE` | Passes an uninterpreted `--type` to `orca orchestration send` and includes it in dry-run output. | `question` |
| `--heartbeat` | None | WebSocket ping interval | 30s |
| `--snapshot-ttl` | None | Bot snapshot lifetime | 5m |
| `--send-timeout` | None | Timeout for one `orca orchestration send` | 120s |
| `--orca-timeout` | None | Timeout for CLI calls other than send (`bot list`, `--version`, `tools add`) | 20s |
| `--reply-poll` | `AGENT_RELAY_REPLY_POLL_MS` | Poll interval when the mailbox is enabled | 20s |
| `--reconnect-base` / `--reconnect-max` | None | Exponential backoff for reconnecting | 1s / 60s |
| `--dry-run` | None | Print CLI arguments to stderr without launching Orca | off |
| `--register-tools` | None | Register the Local MCP tool idempotently at startup and on Bot discovery with `orca bot tools add` | **on** |
| `--outbox-limit` | None | Number of messages to keep in the outbox | 2000 |

If an earlier configuration used `--orca-from` for both sender and mailbox, pass the same handle to both flags. By default, the CLI inherits the parent environment. With `--sanitize-orca-env` enabled, a delivery that receives `consumer_fenced` gets one retry with all `ORCA_*` variables removed.

### Orca CLI executable

Set `ORCA_BIN` or `--orca` to the Orca CLI executable. The desktop executable, such as `C:\Users\<user>\AppData\Local\Programs\orca\Orca.exe`, launches the GUI and does not return from `Orca.exe bot list`, blocking the daemon and `doctor`. Find the executable that responds to `orca --version`. Use `where orca` on Windows or `Get-Command orca` in PowerShell. On this repository's development VM the path is `/home/agent/.orca/cli/bin/orca`.

### Bots on another Orca server

A Bot on another Orca server, such as `orca.sbx`, may reject `orca orchestration send --to bot:<uuid>` with `There is no bot named … on this computer … use --on <server>`. Set `--orca-on <server>` or `AGENT_RELAY_ORCA_ON` to pass `--on <server>`.

If unset, the adapter first checks the Bot's `server`, `on`, `host`, or `environment` in `orca bot list --json`. The observed JSON had none of those fields. If sending fails with an error containing `--on <server>`, the adapter retries once with that server. It logs the source on one line as `orca host: orca.sbx (from bot list|from retry)`.

### Orca CLI failures and recovery

`adapters/orca.OrcaCliAdapter` handles Orca-specific failures without exposing them in `Delivery`. It returns typed `orca.Reason` values and bounds recovery attempts.

| Observed symptom | Cause | Adapter behavior |
|---|---|---|
| `no_active_sender_terminal` | CLI requires a sender terminal or session. | Pass configured `--from` on the first call. Without it, return the reason after the first failure. |
| `consumer_fenced` | The daemon inherited an Orca agent session and is treated as another caller. | Drop `ORCA_AGENT_SESSION_ID`, `ORCA_TERMINAL_HANDLE`, and `ORCA_CHAT_SCRATCH_DIR` from all CLI calls. If fenced again, retry once with all `ORCA_*` variables removed. Return the reason if the retry fails. |
| `--on <host>` required | Target Bot is on another computer or server. | Check `bot list`, then learn the server once from the rejection and cache it. |
| Timeout | CLI never returns, for example when using the GUI executable. | Stop and record `unknown`. Do not resend automatically. |
| `not_found` | Bot is missing. | Return the reason. Retry only if the Worker sends another dispatch frame. |
| Terminal-only mailbox | The mailbox belongs to a terminal. | Log one warning and still read the reply. Use the tool path for continuous operation. |

`daemon/internal/relay/fake.Orca` reproduces the failures for `daemon/internal/relay/orca_failure_test.go`, which checks recovery without a live Orca instance.

CLI calls time out after 20 seconds by default (`--orca-timeout`), or 120 seconds for sends (`--send-timeout`). `--version` times out after 3 seconds. If it does not return, `doctor` reports that the executable may be the desktop app. Timeouts have stable messages such as `orca CLI did not answer within 20s`. `exec.CommandContext` terminates the process.

Configuration validation checks URL scheme and host, the presence of both token fields, the `self-bot-id` UUID format, loopback binding, state directory creation, and backoff bounds. `doctor` reports every item even if an earlier check fails.

### Secret storage

- Provide the Service Token through environment variables or a `--token-file` containing `{"client_id":"…","client_secret":"…"}`. Unix requires mode 0600. On Windows, put the file in a user-only location because the daemon does not check ACLs.
- At startup, `run` generates a 256-bit loopback token and writes JSON with `token`, `url`, and `created_at` to `<state-dir>/mcp-token` with mode 0600.
- `config.Secret` returns `[redacted]` from `String`, `GoString`, and `MarshalJSON`. Logs, errors, and `doctor` show only the source (`environment` or `file:…`).

## Start the daemon

```sh
cd daemon
go build -o relayd ./cmd/relayd

# Check configuration without sending
./relayd doctor --url wss://relay.example.com/ws/device --token-file ~/.config/agent-relay/token.json

# Read the Bot inventory
./relayd inventory
./relayd inventory --json

# Run continuously. Stop with Ctrl-C or SIGTERM.
./relayd run --url wss://relay.example.com/ws/device --token-file ~/.config/agent-relay/token.json

# Preview the delivery plan without sending
./relayd run --dry-run --url ws://127.0.0.1:8787/ws/device
```

### Reconnection and startup failures

`run` continues reconnecting on WebSocket disconnects, failed handshakes, failed heartbeats, and repeated Worker responses of 401 or 403. Exponential backoff starts at 1 second, caps at 60 seconds, and includes jitter. Stop it with Ctrl-C, SIGTERM, or the service manager. Reconnecting prevents the device from silently going offline and missing deliveries. Logs include reason codes only, such as `credential_rejected_403`, `handshake_http_502`, `dial_failed`, `hello_failed`, `read_failed`, `heartbeat_failed`, and `timeout`.

Startup configuration errors exit immediately. Retrying would not fix a missing Worker URL or Service Token, an unwritable state directory, or an unavailable loopback port.

At startup, `run` writes the destination host to stderr with the path and query omitted. It also logs the token source, state directory, Local MCP URL with `<token>` in place of the secret, and the token file path. Stdout carries no diagnostics.

## Run as a service

These examples require manual setup. The repository does not modify OS settings.

### Linux (systemd user unit)

`~/.config/systemd/user/agent-relay.service`

```ini
[Unit]
Description=Agent Relay daemon (relayd)
After=network-online.target

[Service]
Type=simple
ExecStart=%h/bin/relayd run --token-file %h/.config/agent-relay/token.json --url wss://relay.example.com/ws/device
Restart=on-failure
RestartSec=5
# Store secrets in a separate file with mode 0600.
Environment=AGENT_RELAY_STATE_DIR=%h/.local/state/agent-relay
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now agent-relay.service   # Run manually
journalctl --user -u agent-relay -f
```

### Windows Task Scheduler

```powershell
# Example logon task. HKCU credentials require no admin privileges.
$action  = New-ScheduledTaskAction -Execute "$env:LOCALAPPDATA\agent-relay\relayd.exe" `
  -Argument "run --token-file `"$env:APPDATA\agent-relay\token.json`" --url wss://relay.example.com/ws/device"
$trigger = New-ScheduledTaskTrigger -AtLogOn
$settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) `
  -StartWhenAvailable
Register-ScheduledTask -TaskName "AgentRelay" -Action $action -Trigger $trigger -Settings $settings
```

- Put secrets in `%APPDATA%\agent-relay\token.json` with a user-only ACL. Keep actual values out of arguments and environment variables. A DPAPI-encrypted file would need a wrapper to decrypt it and pass `AGENT_RELAY_CLIENT_ID` and `AGENT_RELAY_CLIENT_SECRET`. The wrapper remains unimplemented.
- This implementation leaves task registration and automatic updates to the operator.

## Daemon–Worker frames

This table mirrors the contract in `protocol/README.md`, alongside its schemas and fixtures. Daemon types live in `daemon/internal/wire/frames.go`. The Worker parser lives in `server/src/protocol.ts`.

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

An ACK requires `stage`. The daemon sends `daemon` on receipt before running the CLI, then sends `orca` after the CLI accepts and returns its `messageId`. Both go on the same socket. The Worker rejects an ACK without a stage as `bad_frame`.

The daemon sends `hello` once per connection. It rereads `orca bot list --json` each time so Bot changes appear on reconnection. The command's completion time goes in `observed_at` as RFC 3339. If the read fails, send the cached snapshot and its actual observation time, or omit `observed_at` if there is no cached snapshot. This prevents an empty list from erasing the previous Worker snapshot. See `protocol/README.md`.

The authenticated WebSocket tag or attachment determines device identity. The self-reported `hello.device` is for display.

## Outbox state machine

The daemon writes `<state-dir>/outbox.json` atomically with a temporary file and rename. File mode is 0600.

```text
received ──▶ sending ──▶ delivered ──▶ reply_received
                  │            │              │
                  ├──▶ failed ──┘ (Worker redispatch can return it to sending)
                  └──▶ unknown ──▶ reply_received (a reply proves delivery)
                         ▲
        delivered ───────┘ (error frame: the router does not know the delivery)
                                                 │
                                   Any number of replies in replies[] (state stays the same)
```

- On a Worker `error` frame such as `unknown_message`, look up the relay ID named in `message`, mark its delivery `unknown`, and log it. The Bot may still have the message, so the daemon stops retries without declaring failure. If a reply is rejected after the request reached `reply_received`, the request keeps that state.
- A request can receive any number of replies. The first moves it to `reply_received`. Each reply appends to `replies[]`, carries `kind` (`reply`, `progress`, or `error`) and a body, and becomes a separate Router message.
- If a dispatch repeats for a `delivered` message, repeat only the ACK. The record survives daemon restarts. A Worker retransmission after ACK loss (C-7) uses the same path, so even an ACK lost after running the CLI cannot cause another delivery.
- A duplicate frame while `sending` gets an `in_flight` NACK.
- An Orca timeout, signal, or nonzero exit without JSON leaves delivery `unknown`. The daemon sends a NACK with `code: unknown_outcome`. The Worker records `unknown` and stops retries. See **Failure states** in `protocol/README.md`. The state remains until a human checks Orca or a Bot reply advances it to `reply_received`.
- A definite rejection, such as JSON with `error.code` or failure to start the executable, records `failed`. A new dispatch from the Worker allows one more attempt.
- One record maps `message_id` to `idempotency_key` (defaulting to `message_id` if absent) and `request_id` (Orca's `messageId`).
- `send_message(reply_to=…)` matches any of `message_id`, `request_id`, or `idempotency_key`. A value with no outbox record is rejected.
- `reply.request_id` sent to the Worker always contains the relay's `msg_…`. Resolve any Orca ID from a Bot or mailbox through the outbox before sending. Skip unmapped replies and log only `unknown reply id: N`. The Orca ID goes in `orca_message_id`.
- A reply records `via` as `mcp_tool` or `mailbox`. Deduplication checks two cases.
  - Within one path, Local MCP deduplicates by `kind` and body. The mailbox deduplicates by the mail's own Orca `messageId`. Distinct mails with the same body are separate replies. Duplicates return `duplicate: true` and create no new record or frame.
  - Across paths, the same body with a different `via` creates a single Router reply.

## Local MCP and Bot replies

- Local MCP listens only on 127.0.0.1. Startup rejects a non-loopback `--mcp-addr`.
- The transport is **Streamable HTTP**. Orca owns stdio child processes, and one survived `bot tools rm` in `verify-20261206-local-mcp.md` §6. The daemon owns its HTTP socket, so the socket follows the daemon's lifetime. Responses use SSE as in the live V1 check. The server is stateless.
- Authenticate with the startup loopback token in `Authorization: Bearer <token>` or the path `/t/<token>/mcp`. V1 found no header argument for `orca bot tools add <url>`, so the registered URL is `http://127.0.0.1:8765/t/<token>/mcp`.
- The server exposes one tool.

  | Name | Arguments | Returns |
  |---|---|---|
  | `send_message` | Required `reply_to` and `content`, optional `kind` | `accepted`, `message_id`, `request_id`, `state`, `duplicate` |

  `kind` is `reply` by default. It also accepts `progress`, `error`, and the old alias `answer` for `reply`. Other values produce tool `isError`. See `protocol/README.md`.

  You can reuse `reply_to` for multiple replies. The first advances the state to `reply_received`. Later ones leave it as is. Each becomes a separate `reply` frame and `direction: "received"` message in the Router. Retrying the same call returns `duplicate: true` without sending a frame. If a socket disconnect prevents sending, the daemon logs the failure. The reply is already recorded in the outbox, so the Bot need not resend it.

  The name visible to Bots is `mcp__agent_relay__send_message`. Orca normalizes hyphens to underscores.
- The daemon appends the following reply instructions to the delivered body so the Bot knows the value of `reply_to`.

  ```text
  ---
  [agent-relay] To reply, call mcp__agent_relay__send_message with reply_to="msg_…" and your answer in content.
  ```

  The tool is the primary reply path. Terminal mailbox polling is an opt-in fallback with `--orca-mailbox` and is unsuitable for continuous operation.
- The daemon owns tool registration (`--register-tools`, on by default). At startup and on each `hello` or `bots_refresh` snapshot, it calls `orca bot tools add` only for Bots it has yet to register. `toolNameTaken` counts as success. A failure logs one warning and retries on the next snapshot. Start a new Bot session after registration to use the tool. A configured mailbox can still collect replies from sessions that lack it.
- Empty `reply_to`, empty `content`, and content above 64 KiB return tool `isError` without stopping the process.

## Tests

Run from the repository root, which contains the Go module. Running `go test ./...` from `daemon/` checks only packages below that directory.

```sh
go vet ./...
go test ./...
go test -race ./...
GOOS=windows GOARCH=amd64 go build ./daemon/cmd/relayd
```

The 158 cases include subtests and have no skips. The suite uses fakes to cover the following behavior.

| Target | Coverage |
|---|---|
| `adapters/orca` | Fixed argument array with body and subject absent from argv. `--chat new` only for the local Bot, UUID validation, `messageId` parsing, warning line skipping, and `toolNameTaken` treated as success. Timeout or nonzero exit without JSON yields `unknown`. Nonzero exit with JSON or start failure yields `refused`. A real script verifies that `$(…)` and `;` stay literal. |
| `internal/wss` | Real WebSocket hello, dispatch, and ACK round trip, reconnect after server disconnect, heartbeat ping, retry on 401 or 403 with reason codes, backoff and jitter, and two ACKs for one Orca send when receiving a duplicate dispatch. |
| `internal/localmcp` | `send_message` listing and schema, known `reply_to` acceptance, unknown `reply_to` as `isError`, required inputs, 401 for missing or incorrect token, path token, 403 for non-loopback `RemoteAddr`, refusal to bind to `0.0.0.0`, and token file mode 0600. |
| `internal/dispatch` | Every valid and invalid transition, delivery deduplication across restarts, `unknown` with no automatic retry, explicit retry from `failed`, resolution failure, empty bodies, three reply lookup keys, idempotent replies without overwrites, and deduplication by mail ID and across reply paths. |
| `internal/device` | TTL cache, `Refresh` at connection and on demand with observation time, resolving again at each delivery, ambiguous names, missing Bots, and non-UUID IDs. |
| `internal/config` | Secrets absent from fmt and JSON output, flags before environment before defaults, URL/token/UUID/loopback validation, token file permissions, and `--orca-on` resolution. |
| `internal/relay` | Port declarations (`DeliveryPort`, `ReplyPort`, `TransportPort`, `StatePort`, `Clock`), `bots_refresh` answers (snapshot, `cli_timeout`, `bot_list_failed`), and pure reply-hint and observation-time functions. Covers one sanitized retry for `consumer_fenced`, no retry for `no_active_sender_terminal` without `--from`, one-time `--on` learning and caching, timeout, a single terminal-only mailbox warning, mailbox `requestId` lookup, and unknown ID counts. |
| `cmd/relayd` (local end to end) | Dispatch from fakeTransport, daemon ACK, fakeOrca send with one-time `--on orca.sbx` learning, Orca ACK (`delivered`), and mailbox or tool reply frame (`reply_received`). Identical replies across both paths collapse to one, no reply leaves `delivered`, and refusal returns NACK without a reply. |
| `cmd/relayd` (tool registration) | One `bot tools add` per Bot regardless of repeated snapshots. Warn once on failure and retry on the next snapshot. Ignore rows missing an ID or name. |

### Local and live verification

`daemon/internal/relay/ports.go` declares the side-effect boundaries once. `DeliveryPort` sends, `ReplyPort` fetches replies, `TransportPort` owns the Worker socket, `StatePort` handles the outbox, and `Clock` provides time. The state machine in `internal/dispatch` and Bot snapshot logic in `internal/device` take inputs as arguments. `Delivery` contains the relay message ID, Bot ID, subject, and body. `OrcaCliAdapter` in `adapters/orca` handles Orca IDs, host and terminal handling, CLI environment cleanup, `--from`, `--on`, failure classification, and a bounded retry. `go test` covers delivery through reply without a network, live Orca, or Cloudflare. See `daemon/internal/relay/fake` and `cmd/relayd/local_e2e_test.go`.

Local tests cover the following.

- Frame round trip, daemon and Orca ACKs, and `queued → dispatching → delivered → reply_received`.
- `--on` resolution from `bot list` first, or one retry after learning it from the rejection.
- Mailbox `requestId` correlation and the resulting `reply` frame.
- Refused sends yielding a NACK and no reply, plus all state transitions for retry, idempotency, and destination resolution.
- Configuration validation and keeping secrets out of output.

Live checks cover the following.

- Real Cloudflare Access JWTs, including Service Token acceptance, route-specific `ACCESS_AUD_DEVICE` and `ACCESS_AUD_MCP`, and WSS over TLS through Access.
- The live Orca CLI's `orca bot list --json` shape, `--on` value, and real Bot replies in the mailbox.
- Connection from an MCP client such as Muse, including OAuth or Service Token headers and Connector settings.

`docs/operations/deploy-cloudflare-muse.md` describes a full live verification. Routine checks use local tests without the owner's live environment.

## Behavior carried over from Node to Go

1. Reread `orca bot list --json` on each delivery. Pass only `bot:<uuid>` to `--to`, resolving fresh each time.
2. Launch Orca CLI with an executable and an argument array. Pass the body over stdin with `--body-file -`.
3. Deduplicate dispatches by `message_id`. Include Orca's `messageId` in the ACK so replies can use it as `requestId`.
4. Add `--chat new` only when the target is the local Bot (design F3).
5. Reconnect with exponential backoff from 1s to 60s and jitter. While disconnected, requests wait in the Worker queue.
6. Correlate replies by matching `payload.requestId` to the sent `messageId` (design F4 and F9).
7. Treat `--from` as a claimed sender handle. It grants no authorization (design F10).

Go added a Local MCP server, file-backed outbox with `unknown`, `EnsureTool`, `inventory`, `doctor`, heartbeats, and continuous reconnects after disconnects or 401 responses until the operator stops the daemon.

## Implementation decisions

| Decision | Rationale |
|---|---|
| Append reply instructions to the body. | This gives the Bot a value for `send_message(reply_to=…)`. Mailbox correlation from F4 and F9 still works. Pass nil to `Engine.ReplyHint` to preserve the original body. `run` always adds the hint. |
| Default `--register-tools` to on. | The daemon registers Local MCP for new Bot sessions (design §2.2). One registration per Bot and idempotent `toolNameTaken` handling prevent duplicates across restarts. Disable with `--register-tools=false`. |
| Accept the MCP token in the URL path. | Orca URL source registration has no header option. The server is loopback-only and the token file uses mode 0600. |
| Allow `unknown → reply_received`. | A reply proves delivery. The daemon does not resend and risk duplicate delivery. |
| Default a missing `idempotency_key` to `message_id`. | Worker dispatch frames carry no key. The outbox stores the mapping. |
| Skip malformed `bot list` rows. | As in Node, one missing field should not stop every delivery. |
| Enable mailbox polling only when requested. | The tool is primary. Closing the terminal loses mailbox replies. Log one line indicating mailbox off or on without warning when it is off. |
| Deduplicate identical replies across paths. | When a Bot replies with the same body through the tool and mailbox, the Router receives one reply. |
| Keep many replies per request in `replies[]`. | A single `reply` field would overwrite earlier replies. The first reply sets the state and reply bodies are append-only. MCP deduplicates by body and kind, and the mailbox by mail ID. |
| Use no outgoing transitions from `reply_received`. | Additional replies append to `replies[]` without changing delivery state. |
| Use no migration from outbox `reply` to `replies`. | There was no deployment or reader of the old shape. The old `reply` is ignored and the request keeps its state without its old reply body. Recreate the state directory if needed. |

## Remaining work and live verification

- **Continuous operation on Windows.** Check Task Scheduler or services, starting before logon, and outbox and loopback token handling after restart. This environment verified cross-compilation only.
- **Service Token storage.** A decryption wrapper for Windows DPAPI or Credential Manager remains unimplemented. Linux file storage with mode 0600 was verified.
- **Worker connection.** At this stage the Worker and DO were undeployed, so `hello → dispatch → ack → reply` was exercised only against a fake WebSocket server.
- **Live Bot tool calls.** `orca bot tools add <url> --name agent_relay --bot <name>` and a Bot's `send_message` call were outside this test's scope to avoid waking other Bots. `--register-tools` now defaults on. Register live Bots with the owner's agreement.
- **Mailbox fallback.** Provide the terminal handle for `--orca-mailbox`. `orca orchestration check --terminal` must run in the terminal with that handle. Skip this fallback for continuous operation.
- **Bot membership updates.** Send a snapshot on reconnect via `hello`, or answer a Worker `bots_refresh` with `bots_snapshot` or `bots_refresh_failed`. No periodic refresh or incremental update over an open connection exists. The Worker has no incremental update frame.
- **Mailbox consumption.** Polling with `--peek` leaves replies in Orca. Whether consumption with `--ack` or another mechanism is needed remains unverified.
- **Single implementation.** The Node `src/`, `test/`, and `package.json` were removed. Root `npm test` runs only `npm --prefix server test`. Run `go test ./...` from the repository root to cover both daemon and adapters/orca.
