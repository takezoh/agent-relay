# Run Relay and Orca end to end locally

`scripts/relay-orca-e2e.mjs` runs the repository's Worker under `wrangler dev --local`, a real daemon connected to it over WebSocket, and the real Orca CLI. The script is an MCP client of the Remote MCP device on the Duet mount (`/duet/mcp`). It reads the Orca device's read tools through `call_device_tool`. If you name a dedicated test bot, the daemon hands one message to it.

## Requirements

- Node.js 22.12 or later, npm, and Go 1.26 or later. Use the Wrangler workerd binary for your operating system and CPU.
- An Orca host with the project open. On that host, `orca bot list --json` must succeed and list at least one bot.
- To test the hand-over, use a **dedicated Orca test environment and model test account** on the host. Create a bot named `Agent Relay E2E` in that environment and record its UUID. The bot only has to receive the message; no answer is needed.
- To test the hand-over, open a dedicated sender terminal on the same Orca host and keep it open throughout the test. The daemon passes its handle to `orca orchestration send --from`.

The script builds the daemon and copies the Worker sources and `protocol/` into a temporary directory. It creates stub credentials, the Worker's local storage and the daemon's state directory there. All HTTP and WebSocket listeners bind to loopback. The daemon runs with `--register-tools=false`, so no bot gets a tool registered. The script stops its child processes and removes the temporary directory on exit.

## Linux host

Run these commands in an Orca terminal at the repository root.

```sh
npm --prefix server ci
node scripts/relay-orca-e2e.mjs --orca "$(command -v orca)"
```

Switch to the dedicated test environment and look up the test bot's UUID with `orca bot list --json`.
Open a sender terminal in the Orca UI or create one with `orca terminal create --title 'Relay E2E' --json`.
Run the following in that terminal and enter the test bot's UUID.

```sh
printf 'Test Bot UUID: '
read -r relay_test_bot
node scripts/relay-orca-e2e.mjs --orca "$(command -v orca)" \
  --test-bot "$relay_test_bot" --sender "$ORCA_TERMINAL_HANDLE"
```

## Windows host

Use native Windows Node.js and Go in a native Windows Orca terminal.
Pass an Orca CLI executable that Go can launch directly to `--orca`.
Check the responses to `--version` and `bot list` to confirm that you selected the CLI executable, not the desktop app.

```powershell
npm.cmd --prefix server ci
$relayOrcaCli = (Get-Command orca -CommandType Application -ErrorAction Stop).Source
& $relayOrcaCli --version
& $relayOrcaCli bot list --json
node.exe scripts/relay-orca-e2e.mjs --orca $relayOrcaCli
```

Run the hand-over test in the dedicated environment. Keep the Orca test PowerShell terminal open and run the following.
If you run the commands from a different terminal, pass the test terminal's handle directly to `--sender`.

```powershell
$relayOrcaCli = (Get-Command orca -CommandType Application -ErrorAction Stop).Source
$relayTestBot = Read-Host 'Test Bot UUID'
node.exe scripts/relay-orca-e2e.mjs --orca $relayOrcaCli `
  --test-bot $relayTestBot --sender $env:ORCA_TERMINAL_HANDLE
```

## Interpret the results

- The first `PASS` verifies the real Worker on workerd, the Remote MCP device answering MCP on `/duet/mcp`, the daemon's WebSocket and `hello`, and the bots the daemon declared from the real Orca CLI, seen through `list_agents`. It also verifies that `send_message` refuses an Agent the daemon does not declare (`unknown_agent`) and a device that does not exist (`device_unreachable`), and that neither refusal stored a message.
- The second `PASS` verifies that `get_device_tools` lists the Orca device's three read tools, that `list_items` through `call_device_tool` answers for every declared bot and reads at least one, `get_item` for one open item of each bot, `get_worker` for every running worker, and `list_items` with `worker_waits` for the same answers in one call, each with `waiting_on_human` `yes`, `no` or `unknown`. These only read Orca.
- `--worker <bot UUID>/<dispatch id>` also reads one worker of your own through a bot on the same Orca host, such as a throwaway worker you left at a permission prompt; it should read `blocked` and `waiting_on_human yes`. Stop that worker afterwards with `orca orchestration worker-stop`.
- `--orca-targets <file>` starts relayd with an executors file, as production does (every executor then reads its own bots directly). Pass the same file production uses to check reads on production's path. Without `--test-bot` and `--sender` the run sends nothing, and it connects only to its local Worker.
- `STOPPED BEFORE DELIVERY` is the normal result when you omit the test bot. The script exits before sending anything to a bot.
- The script sends a message only if exactly one declared bot has the name `Agent Relay E2E` and its UUID matches `--test-bot`. The last `PASS` verifies that a retry with the same idempotency key returns the same message, that the same key with a different body is refused, and that the message reaches `state: notified`. The daemon records `mark_notified` only after `orca orchestration send` accepted the notification, and it never acknowledges: `notified` means the bot was handed the notification, and `read` follows only when the bot acknowledges.
- Out of scope: a bot answering through its Local MCP URL (registration is off), real Cloudflare Access JWTs, and connections from outside the computer.

## Runs so far

- Protocol v2, on the Windows development host (2026-12-10, and again on 2026-12-11 after the device WebSocket moved to `/device/ws`): the first `PASS` with 5 declared Agents and both refusals, then `STOPPED BEFORE DELIVERY`, because no dedicated test bot was available.
- Protocol v1, on the Windows development host (2026-12-24, after the move to `/duet/mcp`): both `PASS` lines with 6 declared Agents, `list_items` reading all 6 bots, `get_item` and `get_worker`, then `STOPPED BEFORE DELIVERY`.
- On the Windows development host (2026-12-25, after `get_worker` moved to the full worker record): both `PASS` lines with 6 declared Agents and 6 of 6 bots read. `get_worker` answered for nine running workers on this computer and on the paired server, each `live`, `working`, `waiting_on_human no`, and for a throwaway Claude chat worker held at a permission prompt (`--worker`): `live`, `blocked`, `waiting_on_human yes`. Then `STOPPED BEFORE DELIVERY`. A later run the same day, after `list_items` gained `worker_waits`: eight running workers, each `no` through both `get_worker` and `list_items`.
- On the Windows development host (2026-12-25, after production read a local bot's workers on the paired server as `unknown`): with production's executors file, the code before the fix read two such workers `unknown` through both `get_worker` and `list_items` with `worker_waits`; with the fix they read `live, done, no` and `live, working, no`, and so did the other running workers.
- The hand-over to a dedicated test bot and a run on a Linux host have not been done; the `notified` wait of the hand-over step has not run.
