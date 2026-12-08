# V1: Verify Go Local MCP from an Orca Bot (2026-12-06)

This records V1 from §5 of `docs/design/design-20261206-tech-selection.md`. A minimal Go MCP server ran over loopback HTTP and stdio. Only the author's own Bot, Developer, received the registrations and called each tool once. Both registrations were removed afterward. The verification code lived outside the repository at `/tmp/asr-verify/mcp-go/`. No other Bots received requests.

## 1. Results

| Check | Result |
|---|---|
| MCP server with `github.com/modelcontextprotocol/go-sdk` v1.9.0 | The server used `mcp.NewServer`, `mcp.AddTool[In,Out]`, and `NewStreamableHTTPHandler` or `StdioTransport` in 77 lines. It needed the Go SDK and seven transitive dependencies. |
| Orca transport support | Both registrations succeeded. `orca bot tools add <url>` accepted HTTP with `remote:true`. `orca bot tools add "<command>"` accepted stdio with `remote:false`. |
| Calls from the Bot | Developer called `mcp__verify_go_http__asr_verify_echo` and `mcp__verify_go_stdio__asr_verify_echo` once each. Their `where` values were `http` and `stdio`, respectively, with no errors. |
| Tool names | `mcp__<server-name>__<tool-name>`. Orca normalizes server-name hyphens to underscores (`verify-go-http` → `verify_go_http`). |
| Cleanup | Removed both with `orca bot tools rm` and verified that `orca bot tools --bot Developer --json` returned `own: []` again. |

Orca supports both stdio and HTTP. Choose the daemon transport based on process ownership, ports, and restart behavior.

## 2. Environment

| Item | Value |
|---|---|
| Go | go1.26.1 linux/amd64 |
| Go MCP SDK | `github.com/modelcontextprotocol/go-sdk` v1.9.0 |
| Transitive dependencies | `google/jsonschema-go` 0.4.3, `segmentio/encoding` 0.5.4 (+asm 1.1.3), `yosida95/uritemplate/v3` 3.0.2, `golang.org/x/{oauth2 0.35.0, sync 0.20.0, sys 0.41.0, time 0.15.0}`, `golang-jwt/jwt/v5` 5.3.1 |
| Binary | `mcp-verify` at 12,682,223 bytes (13 MB), built with `go build` without ldflags |
| Orca CLI | Local `orca`. Developer used agent `pi`, and `orca bot tools --bot Developer --json` initially returned `own: []`. |

Install and build.

```sh
mkdir -p /tmp/asr-verify/mcp-go && cd /tmp/asr-verify/mcp-go
# go.mod: module asrverify/mcpgo / go 1.26
go get github.com/modelcontextprotocol/go-sdk@v1.9.0   # -> added v1.9.0
go mod tidy && go build -o mcp-verify .
```

## 3. Verification files

- `main.go` (77 lines) accepts `-transport stdio|http` and `-addr`.
  - Its tool, `asr_verify_echo(text)`, returns `{echo, pid, where, whoami_ok}`. `where` identifies the transport and `pid` is the actual process ID.
  - For HTTP, mount `mcp.NewStreamableHTTPHandler` at `/mcp` on loopback address `127.0.0.1:8791`.
  - For stdio, call `s.Run(ctx, &mcp.StdioTransport{})`. Send all logs to stderr and reserve stdout for the protocol.
- `client/main.go` (64 lines) uses `StreamableClientTransport` and `CommandTransport`. It verifies the server independently before registering with Orca so failures can be isolated.

The standalone client returned the following.

```
--- http:
tool: asr_verify_echo
result(isError=false): {"echo":"from-self-test-http","pid":86765,"where":"http","whoami_ok":true}
--- stdio:
tool: asr_verify_echo
result(isError=false): {"echo":"from-self-test-stdio","pid":86797,"where":"stdio","whoami_ok":true}
```

## 4. Register with Orca

`orca bot tools add --help` shows `orca bot tools add <url|command> [--name <name>] [--bot <name>] [--json]` and describes “an MCP server by its URL or the command that starts it”. Help lists `--source` without explanation. Both sources worked without it.

```sh
# (a) URL source (the HTTP server is already listening)
orca bot tools add --bot Developer --json --name verify-go-http "http://127.0.0.1:8791/mcp"
# -> {"ok":true,"result":{"tool":{"name":"verify-go-http","detail":"http://127.0.0.1:8791/mcp","remote":true}}}

# (b) Command source (launches the stdio server)
orca bot tools add --bot Developer --json --name verify-go-stdio "/tmp/asr-verify/mcp-go/mcp-verify -transport stdio"
# -> {"ok":true,"result":{"tool":{"name":"verify-go-stdio","detail":"/tmp/asr-verify/mcp-go/mcp-verify -transport stdio","remote":false}}}
```

The inventory immediately after registration was as follows.

```json
{"agent":"pi","own":[
  {"name":"verify-go-http","detail":"http://127.0.0.1:8791/mcp","remote":true},
  {"name":"verify-go-stdio","detail":"/tmp/asr-verify/mcp-go/mcp-verify -transport stdio","remote":false}
],"inherited":[],"hostMcpServers":false,"problems":{}}
```

`problems` was empty. Orca reported no startup failure or sign-in request, and the URL passed the reachability check at registration.

## 5. Call from the Bot

Send the request as follows.

```sh
orca orchestration send --from orca_session_id:4daadd2d-... \
  --to bot:Developer --chat new --type question \
  --subject "Call each registered MCP tool once and report the results" \
  --body-file /tmp/asr-verify/question.txt --json
# -> {"ok":true,"result":{"messageId":"msg_1283390a4c61","next":"Developer answers you by mail, ..."}}
```

The body asked Developer to call each tool once and report the exact visible tool name, full result, and full error. It asked Developer to leave both registrations as they were.

Developer's session `orca_session_id:0223783d-9c0a-491b-b075-c9d0944138b1` returned `msg_7ffe2fea4702`.

| Item | HTTP | stdio |
|---|---|---|
| Tool visible to the Bot | `mcp__verify_go_http__asr_verify_echo` (namespace `mcp__verify_go_http`) | `mcp__verify_go_stdio__asr_verify_echo` (namespace `mcp__verify_go_stdio`) |
| Return value | `{"echo":"verify-go-http ping from Developer","pid":86765,"where":"http","whoami_ok":true}` | `{"echo":"verify-go-stdio ping from Developer","pid":86986,"where":"stdio","whoami_ok":true}` |
| Error | No `isError` or exception | None |

- The same Go binary was reachable through both transports. HTTP PID 86765 matched the server left running under `setsid` during the standalone check. Stdio PID 86986 belonged to an Orca child and differed from the standalone test PID 86797. Orca launches the stdio process or reuses an existing child for the tool call.
- `structuredContent` and `content[0].text` returned the same JSON, so structured output survived transport.
- Orca changes hyphens to underscores in tool names. Use the normalized server and tool names in instructions to Bots.

## 6. Cleanup

```sh
orca bot tools rm --bot Developer --json verify-go-http   # -> {"removed":"verify-go-http"}
orca bot tools rm --bot Developer --json verify-go-stdio  # -> {"removed":"verify-go-stdio"}
orca bot tools --bot Developer --json
# -> {"agent":"pi","own":[],"inherited":[],"hostMcpServers":false,"problems":{}}
```

- The original `own: []` state was restored.
- Immediately after `rm`, `pgrep -af mcp-verify` still showed Orca's stdio child PID 86986. The test explicitly stopped it before finishing. When or whether Orca reaps the child, including on Bot restart, remains unverified.
- `--chat new` left one new Developer chat (replying session `0223783d-9c0a-491b-b075-c9d0944138b1`). The test used one round trip and made no further registration changes.

## 7. Observed pitfalls

1. **`--source` is undocumented in help.** Passing a URL or command without it worked. Orca distinguishes them with `remote`. Whether the implementation needs an explicit source remains unverified.
2. **Register a URL after starting its server.** Orca checks reachability at registration, as observed in `design-20261206-muse-bridge.md` F11. Command registration neither launches nor validates the command. A bad command first fails when the Bot calls the tool.
3. **Reserve stdio stdout for JSON-RPC.** One `fmt.Println` line on stdout breaks the protocol. The test uses `log.SetOutput(os.Stderr)` and `fmt.Fprintln(os.Stderr, ...)`. Keep daemon MCP stdout protocol-only and logs on stderr.
4. **Use the normalized tool name.** Orca maps `-` to `_`. Put the normalized name in the daemon's message body or use server names without hyphens.
5. **Orca owns command-source child processes.** Choosing Orca-started stdio or daemon-owned HTTP changes process lifetime, restart, and credential handling. The surviving child after `rm` informs that design choice.
6. **`go get` succeeded over the network** via proxy.golang.org. The cache held only v1.8.0, so CI needs network access to fetch v1.9.0 if uncached.

## 8. Elapsed time

| Work | Time |
|---|---|
| `go get`, build, and standalone test client | About 4 minutes |
| Register URL and command and check inventory | About 2 minutes |
| Send the Bot request and wait | About 3 minutes. The reply took tens of seconds. |
| Cleanup and state verification | About 2 minutes |
| Total (V1) | About 11 minutes |

## 9. Untested behavior

- Registration persistence across Bot or Orca restart. F11 observed `~/.orca/bots/<name>/.orca/bot-tools.json`, but this run did not restart either.
- Windows command sources, including `.exe` launch, path handling, and quoting. This run used Linux.
- HTTPS or remote URLs, OAuth for MCP, and requests with Access Service Tokens.
- Concurrent calls, long-running requests, and timeouts.
- Delivery to other Bots, which was out of scope.

## 10. Effect on the Go daemon decision

The test supports using Go. The official SDK worked through both stdio and Streamable HTTP from Orca, confirming the integration rationale in design §4. Switching transports later would require re-registering the tool. The single 13 MB binary needs no runtime and can register as a `command` source, meeting the distribution requirement.

With a command source, Orca owns the process and the child survived `tools rm`. That lifetime does not fit a daemon that owns WSS, heartbeats, and reconnection. The observed behavior favors running Local MCP inside the daemon and registering it with a loopback HTTP URL. Stdio remains suitable for a helper process that Orca starts and stops. Finalize this choice with V4's service and secret-storage findings.
