# Agent Relay — instructions for coding agents

## What this repository is

One router (the `MessageRouter` Durable Object), one contract, and the devices
that connect to it. A **Device** is the unit of authentication and connection;
an **Agent** lives on exactly one device and is addressed as
`<device_id>/<agent_id>`. The daemon (Go) and the MCP mount (TypeScript) are
device containers, not devices themselves:

| Layer | Where |
|---|---|
| Contract (Agents on Device) | `protocol/`, `server/src/contract/`, `daemon/internal/contract/` |
| Router (the center) | `server/src/router/` |
| Devices | `server/src/devices/{muse,duet,dots}` (TS), `daemon/internal/devices/orca/device/` (Go) |
| Device mounts | `server/src/mounts/mcp/` (`/<device>/mcp`) |
| Device host (daemon) | `daemon/internal/host/` |
| Adapters (external systems) | `server/src/adapters/`, `daemon/internal/devices/orca` (Orca CLI) |
| Surfaces (not on the device contract) | `server/src/surfaces/handoff/`, `server/src/surfaces/transfers/` |
| Edge (Worker entry, auth, settings) | `server/src/edge/` |
| Daemon command | `daemon/cmd/relayd/` |

`agent-auth` is a separate repository and service; the relay does not host
approvals.

## Boundaries that must hold

- `contract/` imports nothing from `router/`, `devices/`, `mounts/`, `surfaces/`
  or `edge/`.
- `router/` does not import `devices/`, `mounts/`, `surfaces/` or `edge/`. The
  Handoff surface registers an op extension (`router/extensions.ts`); the router
  looks it up and does not import it.
- A device or surface may import `router/client.ts`, never `router/worker/`.
- The principal (`human` / `machine`) is decided by the edge and passed in
  `x-relay-principal`; the router does not know a device id such as
  `cf:remote-mcp`.
- The generic `/mcp/<agent>` route is retired. A client reaches a device only
  through its `/<device>/mcp` mount.

## Behaviour to preserve

- A device id comes only from the verified credential, never from a frame.
- A device speaks only for the Agents it declared.
- `requiresHuman` tool calls are refused on a device credential.
- The Access audience is exclusive per route; a token minted for one route must
  not authenticate another.
- Handoff read is behind the human Access app; handoff writes are capability
  URLs.
- Messages are stored in the recipient's inbox; `notify` is a hint; read state
  is one position per recipient Agent.

## Pure rules, ports and tests

- Pure rules take data and return data: `router/domain/`, `contract/`,
  `mounts/mcp/agents.ts`, `devices/muse/reply.ts`, `surfaces/handoff/*` parsing.
- Side effects are at the boundary: `router/worker/` (SQLite/Durable Object),
  `mounts/mcp/host.ts` (MCP HTTP and the router link), `edge/` (Access, HTTP).
- Ports: `router/ports/store.ts`, `mounts/mcp/device.ts` (`DeviceRuntime`),
  `daemon/internal/devices/orca/host/ports.go`.
- Tests use fake ports/stores (`server/test/fake-store.ts`, device runtimes).
  Do not mock `globalThis.fetch` in new tests. Keep the end-to-end workerd and
  Go tests; they prove the adapters.

## Commands

```sh
# boundaries and deployment values (repository root)
npm run lint

# server (Worker, Vitest on workerd)
cd server && npm ci && npm test && npm run typecheck

# Go (daemon, devices, protocol)
go vet ./...
go test ./...
go build -o relayd ./daemon/cmd/relayd
```

Deployment is the owner's step. `server/cloudflare.config.ts` is the `cf`
deployment config; `cf deploy --mode handoffs-toolsmith` from `server`
deploys the Worker. Protocol v2 is a breaking change: update every daemon and
the Access device application's path (`/device/*`) in the same window.

## Never commit deployment values

Do not write account ids, resource ids, app ids, audiences, client ids, service
tokens, passwords, hostnames, domains, email addresses, version ids or commit
ids into source, tests, docs, commit messages or fixtures. Use the operator's
local configuration (outside the repository) for deployment values and
hostnames, Worker secrets for credentials, placeholders in docs
(`<relay-host>`, `<approval-host>`, `<audience>`, `<client-id>`,
`<version-id>`), and reserved test domains and synthetic ids in tests.

If a value reaches a commit, rewrite the history before pushing. A force push
that leaves the value in another branch or in the hosting provider's unreachable
objects has not removed it.

