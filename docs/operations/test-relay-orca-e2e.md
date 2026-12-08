# Run Relay and Orca end to end locally

The remote MCP client connects to a local Worker, which delivers requests to a real daemon over WebSocket.
The daemon launches the real Orca CLI. If you specify a dedicated Bot, the daemon retrieves its normal reply through the mailbox. Check the reply in the Remote MCP inbox.

## Requirements

- Node.js 22.12 or later, npm, and Go 1.26 or later. Use the Wrangler workerd binary for your operating system and CPU.
- An Orca host with the project open. On that host, `orca bot list --json` must succeed and list at least one Bot visible to the daemon.
- To test delivery, use a **dedicated Orca test environment and model test account** on the host. Create a Bot named `Agent Relay E2E` in that environment and record its UUID. The Bot must be able to return the verification string from the prompt as a normal Orca chat reply.
- To test delivery, open a dedicated sender terminal on the same Orca host. Keep it open throughout the test and use its handle as the sender and reply mailbox.

The script starts the repository's Worker and Wrangler with `--local`. It creates stub credentials, the Worker database, and the daemon outbox in a temporary directory for this run. All HTTP and WebSocket listeners bind to loopback. The daemon disables automatic tool registration.
The script uses stub authentication and cleans up child processes and temporary state on exit.

## Linux host

Run these commands in an Orca terminal at the repository root.

```sh
npm --prefix server ci
node scripts/relay-orca-e2e.mjs --orca "$(command -v orca)"
```

Switch to the dedicated test environment and look up the test Bot's UUID with `orca bot list --json`.
Open a sender terminal in the Orca UI or create one with `orca terminal create --title 'Relay E2E' --json`.
Run the following in that terminal and enter the test Bot's UUID.

```sh
printf 'Test Bot UUID: '
read -r relay_test_bot
node scripts/relay-orca-e2e.mjs --orca "$(command -v orca)" \
  --test-bot "$relay_test_bot" --sender "$ORCA_TERMINAL_HANDLE"
```

## Windows host

Use native Windows Node.js and Go in a native Windows Orca terminal.
Pass an Orca CLI executable that Go can launch directly to `--orca`.
Check the responses to `--version` and `bot list` to confirm that you selected the CLI executable.

```powershell
npm.cmd --prefix server ci
$relayOrcaCli = (Get-Command orca -CommandType Application -ErrorAction Stop).Source
& $relayOrcaCli --version
& $relayOrcaCli bot list --json
node.exe scripts/relay-orca-e2e.mjs --orca $relayOrcaCli
```

Run the delivery test in the dedicated environment. Keep the Orca test PowerShell terminal open and run the following.
If you run the commands from a different terminal, pass the test terminal's handle directly to `--sender`.

```powershell
$relayOrcaCli = (Get-Command orca -CommandType Application -ErrorAction Stop).Source
$relayTestBot = Read-Host 'Test Bot UUID'
node.exe scripts/relay-orca-e2e.mjs --orca $relayOrcaCli `
  --test-bot $relayTestBot --sender $env:ORCA_TERMINAL_HANDLE
```

## Interpret the results

- The first `PASS` verifies the real Worker and Remote MCP, the real daemon's WebSocket and authenticated Local MCP health check, Bot discovery through the real Orca CLI, and rejection of a request to an unregistered UUID.
  `STOPPED BEFORE DELIVERY` is the normal result when you omit the dedicated Bot. The script exits before sending a request.
- The script delivers a request only if both the UUID and the dedicated Bot name match. The second `PASS` verifies the daemon and Orca acknowledgments, the correlated mailbox reply, and that polling again leaves exactly one reply. It also verifies that a retry with the same idempotency key returns the original request ID and that changing the body with the same key is rejected.
- This procedure exercises the mailbox reply path. The primary reply path, in which the Bot calls Local MCP `send_message`, real Cloudflare Access JWTs, and external connections to a published MCP endpoint are outside the scope of this verification.

The run on orca.sbx reached the first `PASS` and `STOPPED BEFORE DELIVERY` because the dedicated Bot was unavailable.
Delivery, replies, and deduplication with a dedicated Bot, as well as execution on a Windows host, remain unverified.
