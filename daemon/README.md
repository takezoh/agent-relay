# relayd, the local Go daemon

Run one `relayd` process per computer. It is the container for the Orca device (protocol v2, `protocol/README.md`): it connects to the Worker over WSS, runs the Orca device that declares the Orca bots it can reach as Agents, hands each bot's unread messages to the bot with `orca orchestration send`, and serves the relay's tools to the bots from a loopback MCP server. The daemon uses no LLM and keeps no message state: the inbox and the read positions are the router's. It keeps only which bot chat each relay thread runs in (below).

- `docs/design/design-20261206-muse-bridge.md` records the Orca findings this daemon relies on (F3, F10, the `--on` behaviour).
- `docs/design/design-20261206-tech-selection.md` records the decision to use Go.
- `docs/design/verify-20261206-local-mcp.md` records bot calls to a Go MCP server and the stdio pitfalls.

## Components

```text
go.mod at repository root   github.com/takezoh/agent-relay, Go 1.26
protocol/                   The contract, embedded for Go (version, tools.json)
daemon/
  cmd/relayd/main.go        Subcommands: run / inventory / doctor / mcp-stdio / version
  cmd/relayd/run.go         Wiring: config → agent tokens → Local MCP → tool registrar → relay loop
  cmd/relayd/tools.go       Tool registration per bot; declares only the bots registered
  cmd/relayd/executors.go   Builds the Orca executors (this computer, sbx VMs)
  cmd/relayd/inventory.go   Displays the bots of every executor
  cmd/relayd/doctor.go      Checks configuration and CLI connectivity without sending
  cmd/relayd/mcpstdio.go    mcp-stdio: a bot's stdio MCP relayed to its Local MCP endpoint
  internal/config/          Reads and validates configuration. Secret values stay out of output.
  internal/transport/       Long-running WebSocket client with reconnection and heartbeats
  internal/host/            The generic device host: WSS loop, Agent-call matching, notify dispatch
  internal/devices/orca/    The Orca device: CLI binding, Agent inventory, hand-over rules, delivery
  internal/devices/orca/handoff/    Pure hand-over rules: the in-order pass, the notify queue, the Orca mail format
  internal/threadchat/      Which bot chat each relay thread runs in: pure table, retention, file store
  internal/localmcp/        Streamable HTTP MCP server on loopback, one token per bot
  internal/mcpbridge/       Pure JSON-RPC relay between two MCP connections (used by mcp-stdio)
  internal/devices/orca/agents/     Bot snapshot with TTL, resolution at hand-over, Agent declaration
  internal/fleet/           Bots across several Orca executors
  internal/contract/        Frame types defined by the protocol/ contract
```

The two direct dependencies are `github.com/modelcontextprotocol/go-sdk` for MCP and `github.com/coder/websocket` for WebSocket. TLS uses the standard library. The build produces one binary, and a single command cross-compiles it for windows/amd64.

## Configuration

Flags take precedence over environment variables. If both are absent, the default applies. `run` and `doctor` read the same configuration.

| Flag | Environment variable | Meaning | Default |
|---|---|---|---|
| `--url` | `AGENT_RELAY_WS_URL` | Worker's device WebSocket, `/device/ws`. A URL without a path gets `/device/ws`. Use `wss://`, or `ws://` for a local Worker. | Required |
| `--device-name` | `AGENT_RELAY_DEVICE_NAME` | Device display name | Host name |
| `--host-name` | `AGENT_RELAY_HOST_NAME` | Stable name of this computer, lower-cased. Sent as `X-Relay-Host`; the Worker keys the device by `ws:<client id>:<host name>`, so daemons that share one Service Token stay separate. Changing it creates a new device. | OS host name |
| `--token-file` | `AGENT_RELAY_TOKEN_FILE` | Service Token JSON file with mode 0600 | None |
| None | `AGENT_RELAY_CLIENT_ID` / `AGENT_RELAY_CLIENT_SECRET` | Service Token supplied through the environment | None |
| `--state-dir` | `AGENT_RELAY_STATE_DIR` | Holds `agent-tokens.json` and `thread-chats.json` | `os.UserConfigDir()/agent-relay` |
| `--orca` | `ORCA_BIN` | Orca CLI executable | `orca` |
| `--orca-on` | `AGENT_RELAY_ORCA_ON` | Orca server hosting the bots, passed to `orca orchestration send --on`. If empty, resolve it automatically. | None |
| `--orca-targets` | `AGENT_RELAY_ORCA_TARGETS` | JSON file naming the Orca executors on this computer (see below) | This computer only |
| `--self-bot-id` | `AGENT_RELAY_SELF_BOT_ID` | UUID of the device's own bot. Adds `--chat new` for a matching recipient (design F3). | None |
| `--orca-from` | `AGENT_RELAY_ORCA_FROM` | Orca handle passed to `--from` on each send | None |
| `--sanitize-orca-env` | None | Remove inherited session variables from Orca CLI child processes | off |
| `--mcp-addr` | `AGENT_RELAY_MCP_ADDR` | Local MCP listen address, limited to loopback | `127.0.0.1:8765` |
| `--tool-name` | `AGENT_RELAY_MCP_TOOL_NAME` | MCP server name registered with bots. Hyphens are disallowed. | `agent_relay` |
| `--send-type` | `AGENT_RELAY_SEND_TYPE` | Passed uninterpreted as `orca orchestration send --type`. Orca starts a new chat only for `question` or `handoff`. | `question` |
| `--register-tools` | None | Register the Local MCP tool with every bot (`orca bot tools add`). Only bots registered this way are declared. `false` declares every bot and leaves the tool URLs to you. | **on** |
| `--dry-run` | None | Log the Orca send instead of running it. Nothing is handed over, so nothing is acknowledged. | off |
| `--heartbeat` | None | WebSocket ping interval | 30s |
| `--snapshot-ttl` | None | Bot snapshot lifetime | 5m |
| `--send-timeout` | None | Timeout for one `orca orchestration send` | 120s |
| `--orca-timeout` | None | Timeout for CLI calls other than send (`bot list`, `--version`, `tools add`) | 20s |
| `--reconnect-base` / `--reconnect-max` | None | Exponential backoff for reconnecting | 1s / 60s |

By default, the CLI inherits the parent environment. With `--sanitize-orca-env`, the known Orca session variables are dropped from every CLI call, and a send that still receives `consumer_fenced` gets one retry with all `ORCA_*` variables removed.

### Orca CLI executable

Set `ORCA_BIN` or `--orca` to the Orca CLI executable. The desktop executable, such as `C:/Users/<user>/AppData/Local/Programs/orca/Orca.exe`, launches the GUI and does not return from `Orca.exe bot list`, blocking the daemon and `doctor`. Find the executable that responds to `orca --version`. Use `where orca` on Windows or `Get-Command orca` in PowerShell.

### Executors

Set `--orca-targets` to a JSON file that names where the Orca CLI runs on this computer. Each executor is a chain of hops: an empty chain is this computer's Orca, and `{"kind": "sbx", "vm": …}` runs `sbx exec -i <vm> <orca> …` inside a sandbox VM on this computer. sbx v0.54.1 has no `--no-progress` flag, so none is passed. The VM's `PATH` does not hold the Orca CLI, so an sbx executor sets `"orca"` to the CLI's absolute path inside the VM (for example `/home/agent/.orca/cli/bin/orca`). Every computer runs one relayd that connects to the relay directly; no executor crosses to another computer. See `docs/operations/orca-targets.example.json`. Nothing replaces `--no-progress`: relayd passes no `-t`, and it reads Orca's JSON from stdout between the first `{` and the last `}`, so a line printed around it does not break parsing.

List only the executors this computer has. The example has both kinds; on a computer where Orca runs only inside sandbox VMs (no `orca` command on the computer itself), leave out the `local` target, or every bot list through it fails. `relayd doctor` checks each executor's program first and says so: a missing `orca` for the `local` target, or a missing `sbx`. When no target is local, doctor does not require this computer's Orca CLI.

The daemon lists every executor's bots with `orca bot list --json`, sends to each bot through the executor whose Orca holds it directly (never with `--on`), and registers the tool per executor: a local bot gets `http://127.0.0.1:<port>/t/<token>/mcp`, and a bot in a sandbox VM gets `http://host.docker.internal:<port>/t/<token>/mcp`, or the command below when its executor sets `"relayd"`. A bot that no executor holds directly is left out and is shown by `relayd inventory --targets …` with the reason.

Each executor's read is independent. Bots of every executor that answers are published, even when another executor fails. An executor whose Orca is not running (`runtime_unavailable`) holds no Bots and is logged as `info: executor <name>: no Orca is running there …`. A failing executor is logged as `error: executor <name>: bot list failed: orca bot list exited <exit status>[ (<JSON error code>)]: <message>`, where the message is the CLI's own JSON error or its first stderr line. Only when no executor answers does `hello` fall back to the cached bot list, or to an empty one.

### Bots in a sandbox VM: the stdio relay

Orca (measured with 1.4.286) refuses to register an MCP server URL that is plain `http` on a host other than `localhost`, `127.0.0.1` or `[::1]`: `orca bot tools add http://host.docker.internal:…` fails with "This app isn’t supported yet." before it connects. It runs no such check on a command. So an sbx executor names relayd's absolute path inside the VM as `"relayd"`, and each of its bots gets the command

```
AGENT_RELAY_MCP_TOKEN=<token> <relayd> mcp-stdio --url http://host.docker.internal:<port>/mcp --token-sha256 <fingerprint>
```

`relayd mcp-stdio` is an MCP server on stdio that relays every JSON-RPC message, unchanged, to the bot's Local MCP endpoint over Streamable HTTP, and every answer back. It holds no state. When the endpoint cannot take a request (the daemon is down, or the token is not declared), the bot gets a JSON-RPC error for that request and the relay ends. It never prints the token: errors show the endpoint as `/t/<token>/mcp`.

The token is in the tool's environment, not in its arguments. Orca keeps a command source's leading `KEY=VALUE` words as the tool's environment and shows a command tool as its program and arguments only, so the token does not appear in `orca bot tools` lists or detail. The arguments carry the endpoint without the token and `--token-sha256`, the first 16 hex digits of the token's SHA-256. `mcp-stdio` refuses to start when the two disagree, and a new token changes what Orca shows, so relayd replaces the registration. A registration written before this, with `--url …/t/<token>/mcp`, still works, and relayd replaces it with the environment form at its next bot snapshot because Orca shows something else.

The VM needs its own relayd binary at that path (it runs only `mcp-stdio` there). `"relayd"` must be an absolute path of letters, digits, `.`, `_`, `+`, `-` and `/`, so Orca's command parser keeps it as one word and `orca bot tools --json` shows the command back unchanged (its `detail`, without the environment); relayd compares that with the command it would register and leaves a registration that is already right alone. Without `"relayd"`, the executor's bots get the URL as before.

### Bots on another Orca server

Without executors, a bot on another Orca server, such as `orca.sbx`, may reject `orca orchestration send --to bot:<uuid>` with `There is no bot named … on this computer … use --on <server>`. Set `--orca-on <server>` to pass `--on <server>`. If unset, the adapter first checks the bot's `server`, `on`, `host` or `environment` in `orca bot list --json`; if sending fails with an error containing `--on <server>`, it retries once with that server and caches it. It logs the source as `orca host: orca.sbx (from bot list|from retry)`.

### Secret storage

- Provide the Service Token through environment variables or a `--token-file` containing `{"client_id":"…","client_secret":"…"}`. Unix requires mode 0600. On Windows, put the file in a user-only location because the daemon does not check ACLs.
- `<state-dir>/agent-tokens.json` (mode 0600) holds one Local MCP token per bot. It survives restarts so each bot keeps its registered URL. Only the bots declared now resolve.
- `<state-dir>/thread-chats.json` (mode 0600) maps each relay thread to the bot chat it runs in. It holds no secret and no message text. Deleting it makes every thread's next message start a new chat.
- `config.Secret` returns `[redacted]` from `String`, `GoString` and `MarshalJSON`. Logs, errors and `doctor` show only the source (`environment` or `file:…`).

## Start the daemon

```sh
go build -o relayd ./daemon/cmd/relayd

# Check configuration without sending
./relayd doctor --url wss://relay.example.com/device/ws --token-file ~/.config/agent-relay/token.json

# Read the bot inventory
./relayd inventory
./relayd inventory --json

# Run continuously. Stop with Ctrl-C or SIGTERM.
./relayd run --url wss://relay.example.com/device/ws --token-file ~/.config/agent-relay/token.json
```

`doctor` reports every item even if an earlier one fails: configuration, state directory, Service Token, agent token file mode, Local MCP address, Orca CLI (`--version`, skipped when no executor is local), bot list, executors file, each executor (its program, then one bot list) and tool registration.

### Reconnection and startup failures

`run` keeps reconnecting on WebSocket disconnects, failed handshakes, failed heartbeats and Worker responses of 401 or 403. Exponential backoff starts at 1 second, caps at 60 seconds and includes jitter. Each failed attempt is logged as `connection failed (reason=<code>): <detail>; retrying`. The code groups failures: `credential_rejected_403`, `handshake_http_404`, `dial_failed`, `hello_failed`, `read_failed`, `heartbeat_failed`, `timeout`. The detail says what to fix: for an HTTP answer to the upgrade it is the status, the `cf-ray` and a short body snippet (an HTML page is reduced to its title), for example `handshake returned HTTP 404 (cf-ray …): {"ok":false,"error":{"code":"not_found","message":"No route for /ws/device."}}`; otherwise it is the dial error (DNS, TCP, proxy, TLS). The values of the Service Token headers and the URL's query are replaced before the line is written.

Startup configuration errors exit immediately. Retrying would not fix a missing Worker URL or Service Token, an unwritable state directory or an unavailable loopback port.

## What the daemon does on the socket

The frames are defined in `protocol/README.md`; the Go types are in `internal/contract/frames.go`.

- **`hello`**, once per connection. The daemon re-reads every executor's bot list, ends the calls still waiting on the previous socket, and declares the bots. If the read fails it declares the cached snapshot with its real observation time, or omits `observed_at` so the router keeps the list it has.
- **`agents_refresh`**. The daemon re-reads the bots and answers `agents_snapshot`, or `agents_refresh_failed` with `cli_timeout` or `bot_list_failed`. A bot that left Orca is no longer declared.
- **`notify{agent_id}`**. The daemon schedules a hand-over pass for that bot (below). The read loop never waits on the router; passes run on their own goroutine.
- **`agent_call` / `agent_result`**. The daemon calls the router for two reasons: its own passes (`list_messages`, `acknowledge`) and the bots' tool calls through Local MCP. Each call carries a `call_id`; a call whose socket closes fails with `ErrLinkLost`.

## Hand-over to Orca bots

The rules are in `internal/devices/orca/handoff`, pure and tested without a socket or an Orca process.

1. A pass reads the bot's unread messages in inbox order, 20 at a time.
2. For each message it re-reads the bot list to pin the bot, formats the Orca mail and runs `orca orchestration send`.
3. After Orca accepts the send, it acknowledges the message, which moves the bot's read position past it.
4. It stops at the first message it cannot hand over or acknowledge. The position never passes a message the bot has not received. The next `notify` or reconnect starts again from that message.

One pass runs per bot at a time. A `notify` that arrives during a pass makes exactly one more pass run after it.

### One chat per relay thread

A relay thread's first message starts a new chat on the bot (`--chat new`, titled from the subject). The rest of the thread goes to that chat (`--chat <id>`). A new chat loads the bot's tools when it starts, so the bot can answer through the Local MCP tool even when the tool was registered after its other chats began. The Home chat is not used.

- The chat id comes from Orca's full send record (`--full`): `message.to_handle` is `orca_session_id:<chat id>`, and a bot chat's id is that session id (orcad 1.4.286). If Orca does not name the chat, the thread's next message starts another chat.
- `internal/threadchat` holds the rules: the key is bot and thread (the router's `thread_id`, the thread's first message), and the table is saved to `<state-dir>/thread-chats.json` after every change. A thread quiet for 30 days, or beyond the 2000 most recently used, starts a new chat if it continues.
- The message that started a chat is handed over again (after a lost acknowledge or an unknown outcome) with `--chat new` under the same `--retry-request` id, so Orca replays it instead of opening a second chat.
- When Orca refuses `--chat <id>` with `bot_chat_not_found` (the chat was closed or deleted), nothing was sent and Orca keeps no receipt for a refusal. The daemon forgets that chat and sends the same message, with the same request id, to a new chat.
- Both executors work the same way: the arguments reach the sandbox VM's Orca unchanged through `sbx exec -i`.

Nothing is skipped and no error goes back to the sender. The causes of single-message failures are cut at the source:

| Cause | Where it is handled |
|---|---|
| Empty or oversized body | The router refuses it at `send_message`. Its limit (64 KiB) is below Orca's request limit (1 MiB, measured on Orca 1.4.300). |
| Unknown outcome (the CLI timed out after Orca may have taken the message) | Every send carries `--retry-request`, a UUID derived from `<message id>/<bot id>`. The next pass resends with the same id and the same payload, and Orca replays the first send instead of delivering again (measured on Orca 1.4.300: the second send returned the first `messageId`). |
| The bot left Orca | It is withdrawn from the declaration, so new messages to it are refused with `unknown_agent`. |

What remains is bot-wide or device-wide (Orca not answering, the socket down). The position does not move, and the pass runs again on the next notify or reconnect.

### The Orca mail

```text
[agent-relay] from=cf:remote-mcp/muse message_id=msg_… kind=message sent_at=…
The sender's message is between the lines "--- begin 1a2b3c4d5e6f7a8b ---" and "--- end 1a2b3c4d5e6f7a8b ---". …
To answer, call the send_message tool of the agent_relay MCP server (mcp__agent_relay__send_message) with to="cf:remote-mcp/muse" and reply_to="msg_…". That tool is the only way an answer reaches the sender: do not answer with an Orca reply or `orca orchestration reply`, which goes to the relay daemon and is never delivered. If this chat has no agent_relay tool, say so here instead of answering another way.
--- begin 1a2b3c4d5e6f7a8b ---
<the sender's body>
--- end 1a2b3c4d5e6f7a8b ---
```

The relay's header comes first and the sender's text follows between two boundary lines, so nothing the sender wrote can pass for the header. The boundary is 16 hex characters of SHA-256 over the message id and the body: the sender does not know the id while writing, and a resend carries exactly the same payload.

### Orca CLI failures and recovery

`devices/orca.OrcaCliAdapter` handles Orca-specific failures. It returns typed `orca.Reason` values and bounds its own recovery to one retry per cause.

| Observed symptom | Cause | Adapter behaviour |
|---|---|---|
| `no_active_sender_terminal` | The CLI requires a sender terminal or session. | Pass the configured `--from` on the first call. Without it, return the reason. |
| `consumer_fenced` | The daemon inherited an Orca agent session and is treated as another caller. | With `--sanitize-orca-env`: drop `ORCA_AGENT_SESSION_ID`, `ORCA_TERMINAL_HANDLE` and `ORCA_CHAT_SCRATCH_DIR` from every CLI call, and if still fenced, retry once with all `ORCA_*` variables removed. Without it, return the reason. |
| `--on <host>` required | The bot is on another Orca server. | Check `bot list`, then learn the server once from the rejection and cache it. |
| Timeout | The CLI did not return in time. | Return `timeout` without retrying. The pass stops, and the next pass resends with the same `--retry-request`. |
| `not_found` | The bot is missing. | Return the reason. The bot is withdrawn from the declaration at the next `agents_refresh` or `hello`. |

`daemon/internal/devices/orca/host/fake.Orca` reproduces these failures, including the `--retry-request` replay, for `orca_failure_test.go` and `cmd/relayd/local_e2e_test.go`.

## Local MCP for bots

- Local MCP listens only on loopback. Startup rejects a non-loopback `--mcp-addr`, and requests from a non-loopback address get 403.
- The MCP SDK's DNS-rebinding guard is off. It refuses a loopback request whose `Host` is not localhost, and a sandbox VM's bridge arrives as `Host: host.docker.internal:8765` (measured: `initialize` got 403 `Forbidden`). Every request has resolved a declared bot's token before it reaches the SDK, and a rebinding page cannot know that token.
- The transport is Streamable HTTP. Orca owns stdio child processes, and one survived `bot tools rm` in `verify-20261206-local-mcp.md` §6. The daemon owns its HTTP socket, so the socket follows the daemon's lifetime.
- Each bot has its own token, in the path `/t/<token>/mcp` registered with that bot (`orca bot tools add <url>` has no header option) or as `Authorization: Bearer <token>`. The token names the calling bot, and the daemon relays its calls as that Agent. A token of a bot outside the current bot list gets 401. A token of a bot in the list whose registration has not finished gets the MCP handshake and the tool list, and every tool call answers `agent_not_declared`; only a declared bot's calls reach the relay. The handshake is needed because `orca bot tools add <url>` probes the URL with an MCP `initialize` before it saves the tool; a 401 there sends Orca to OAuth discovery, which the Local MCP does not offer, and Orca refuses the tool with "This app isn't supported yet." The same probe accepts `http://` only for `localhost`, `127.0.0.1` and `[::1]` (orcad 0.1.0+ccfb97c13fb4), so a URL tool at `http://host.docker.internal:…` is refused with the same words.
- The server serves the tools of `protocol/tools.json` (`list_agents`, `list_devices`, `send_message`, `list_messages`, `get_message`, `acknowledge`, `get_device_tools`, `call_device_tool`) and has no tool logic of its own: each call becomes an `agent_call` for the bot, and the router's refusal comes back as a tool error. Before the daemon first connects, a call says the relay is not connected; while the socket is down, a call fails as a tool error.
- A `call_device_tool` waits for the router's answer its `timeout_seconds` (default 30) plus 5 seconds; every other call waits 30 seconds.
- The daemon declares no device tools of its own: its `hello` carries no `tools`, and a `tool_call` is answered `unknown_tool`.
- The name visible to bots is `mcp__agent_relay__send_message`. Orca normalises hyphens to underscores.
- The daemon owns registration (`--register-tools`, on by default). At each `hello` or `agents_refresh` it handles only bots not yet registered by this process: it reads the bot's own tools (`orca bot tools --bot <name> --json`), keeps a registration at the same URL, replaces one at another URL (`rm`, then `add`), and adds a missing one; a `toolNameTaken` from that add means the list was stale and counts as success. A bot whose registration fails is not declared, gets one warning, and is retried at the next snapshot. A bot session started before registration does not have the tool.
- `orca bot tools --json` is two server calls: the bot's own list, then a live status check that starts the bot's Claude Code (or Codex), polls its MCP servers for up to 30 seconds and closes it. The command fails as a whole when that check fails, for example with `runtime_error` "Claude Code tool check is still closing. Try again once it stops." or by outliving the CLI timeout. `bot tools add` and `rm` run no such check. On those two failures only, the daemon registers without the list: it removes the tool's name and then adds it at the current URL. A failed remove (no tool of that name yet) does not stop the add, and the add's answer decides. This path does not depend on recognising Orca's "name taken" refusal, which Orca has reported as a `toolNameTaken` code in different places and, on the Windows host, only as the sentence "This bot already has a tool named <name>." Any other list failure (Orca not running, an unknown bot, unreadable output) fails the registration as before.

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
ExecStart=%h/bin/relayd run --token-file %h/.config/agent-relay/token.json --url wss://relay.example.com/device/ws
Restart=on-failure
RestartSec=5
Environment=AGENT_RELAY_STATE_DIR=%h/.local/state/agent-relay
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now agent-relay.service
journalctl --user -u agent-relay -f
```

### Windows Task Scheduler

```powershell
# Example logon task. HKCU credentials require no admin privileges.
$action  = New-ScheduledTaskAction -Execute "$env:LOCALAPPDATA\agent-relay\relayd.exe" `
  -Argument "run --token-file `"$env:APPDATA/agent-relay/token.json`" --url wss://relay.example.com/device/ws"
$trigger = New-ScheduledTaskTrigger -AtLogOn
$settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) `
  -StartWhenAvailable
Register-ScheduledTask -TaskName "AgentRelay" -Action $action -Trigger $trigger -Settings $settings
```

Put secrets in `${APPDATA}/agent-relay\token.json` with a user-only ACL. A DPAPI-encrypted file would need a wrapper to decrypt it and pass `AGENT_RELAY_CLIENT_ID` and `AGENT_RELAY_CLIENT_SECRET`; the wrapper is not implemented.

## Tests

Run from the repository root, which contains the Go module.

```sh
go vet ./...
go test ./...
GOOS=windows GOARCH=amd64 go build ./daemon/cmd/relayd
```

`go test -race ./...` needs cgo and a C compiler; it was not available where this version was written.

| Target | Coverage |
|---|---|
| `daemon/internal/devices/orca` | Fixed argument array with body and subject absent from argv, `--chat new` for the own bot, `--chat new|<id>` with `--full` for a thread's chat and the chat id read from `message.to_handle`, `bot_chat_not_found` as a gone chat, `--retry-request` derived from the key as a UUID, `messageId` parsing, `toolNameTaken` as success, refusal and unknown outcome classification. |
| `internal/threadchat` | A thread's first message starts a chat and the rest follow it, per bot; the starting message repeats its send; a gone chat is forgotten only if still current; retention by age and count; the file survives a restart with mode 0600, and a corrupt one is an error. |
| `internal/devices/orca/handoff` | In-order pass across pages, stop at the first failure and resume there, stop when acknowledge fails, no loop when the position does not move, notify coalescing, the mail format and boundary, the idempotency key. |
| `internal/devices/orca/host` | `agents_refresh` answers, call matching and failure on link loss, and the Orca failure recoveries above. |
| `internal/localmcp` | The protocol tools, calls relayed for the bot that made them, router refusals as tool errors, only declared bots' tokens, per-bot URLs, loopback-only binding and clients, token file mode 0600 across restarts. |
| `internal/transport` | Hello and refresh round trip, reconnect, heartbeat, retry on rejected credentials and dial failures, reason codes, backoff, headers. |
| `internal/contract`, `protocol` | Frames match the schemas; fixtures round-trip. |
| `cmd/relayd` (tool registration) | One registration per bot, a bot that cannot be registered is not declared and is retried, a bot that left is withdrawn and keeps its token, per-executor hosts. |
| `cmd/relayd` (local end to end) | Against the in-memory router (`relay/fake.Router`) and the scripted Orca CLI: hand-over with `--on` learning, a bot answering through its own Local MCP URL, a refused send stopping the pass and resuming in order, an unknown outcome resent and replayed once, messages stored while away handed over after `hello`, a bot that left Orca withdrawn; one chat per thread for the local and the sbx executor, a gone chat started over, the mapping kept across a restart, a resent starting message replayed. |

`scripts/relay-orca-e2e.mjs` runs the real Worker, the real daemon and the real Orca CLI; see `docs/operations/test-relay-orca-e2e.md`.

## Remaining work and live verification

- **Continuous operation on Windows.** Task Scheduler or a service, starting before logon, and the agent token file after restart.
- **Service Token storage.** A decryption wrapper for Windows DPAPI or Credential Manager is not implemented.
- **Live hand-over to a bot.** The E2E script hands a message to a dedicated test bot only when one is supplied; the run so far stopped before delivery.
- **Live bot tool calls.** A real bot calling `send_message` through its registered Local MCP URL.
