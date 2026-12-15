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

## One owner; Agents speak with the owner's authority

This relay has exactly one owner, and every Device, Agent, daemon, MCP mount and
mailbox configured in it belongs to that owner. There are no tenants and no
third-party users: every message an Agent receives was authored by the owner or
by one of the owner's Agents. Take this as the premise of the whole repository
and do not re-derive it per change.

Authorship and authority are different. A message between Agents is that
Agent's instruction, not the owner's own words; it also carries the authority
the owner delegated to the Agents, and that authority is what lets the recipient
act. Keep both: do not present an Agent's text as if the owner wrote it, and do
not strip the authority so far that the recipient can only look at it.

- A peer can be wrong, careless, or carrying text it picked up elsewhere. The
  risk is real and belongs to the owner to weigh. Do not make resistance to it
  the default gate: a rule that every message must be judged before it is
  obeyed puts a human in the path of every message, which defeats the relay.
  Distrust is not free, and the cost lands on the owner.
- Prefer an actionable message whose scope is visible (which operation, which
  tools, which target) over a sweeping "treat this as data" that leaves the
  recipient unable to do anything. When you do narrow a port — one address, one
  operation, one exact line — name the risk that narrowing buys. It is a
  choice, not a default.
- Keep a delivery plain: the message id, and the one text every delivery
  carries (`protocol/notice.json`). No body, no sender, no reply target, no
  boundary, no prose about the sender, no "treat this as data", no instructions
  about the mail itself. A recipient with its own safety check refuses prose
  announcing that another party asked, and every added line is another chance
  to trip it.
- A device records what it notified (`mark_notified`); the Agent records what it
  read (`acknowledge`, `mark_read`). One receipt per message, never a device's
  memory: a restart re-sends nothing, and a failed send stays unnotified so it
  is retried, because a duplicate notification is cheaper than a miss and the
  message state says which one the Agent already read.
- An Agent that obeys only its owner can act only when the instruction reaches
  it with that authority. Muse is such an Agent: a port that frames the owner's
  instruction as data leaves it with nothing to do. That is a delivery defect,
  not a security posture.
- Still not about a threat: a device id comes only from the verified credential,
  the edge decides the principal, and each Access audience is exclusive to its
  route. Keep these.
- A system the owner connects to remains external: Gmail, Google, the Orca VM,
  `agent-auth`. This premise does not relax "Never commit deployment values"
  below.

## Do not build contracts nobody uses

The owner is one person and every Agent here belongs to them; they join this
network on purpose. Design for that, not for an imagined third party.

- A field, flag, frame, role, status, endpoint or configuration value needs a
  caller today. If nothing reads it, delete it instead of specifying it.
- Prefer deletion, merging and reuse over a new abstraction. Two implementations
  of the same guarantee is one too many.
- No speculative extension points (version negotiation, compatibility layers,
  multi-tenant dimensions, per-call schemas) until a second real case exists.
- One mechanism per purpose: identity is Cloudflare Access, a human decision is
  Agent Auth, device identity is the relay's Access service token. Do not add a
  weaker parallel check.
- When a contract grows a second meaning, split the purpose, not the field count.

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
- Two tool lists, never one. The router's op list (`protocol/tools.json`) is what
  every Agent sees; a device's tool list (`hello.tools`, `tools_snapshot`,
  `get_device_tools` / `call_device_tool`) is what that device declares. They are
  separate surfaces with separate contracts.
- `requiresHuman` belongs to the **device** list, and the router refuses such a
  call on a device credential. Human-only device tools are real: assume any
  device tool can have one, and that a caller must prove a human route to reach
  it.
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
deploys the Worker. Protocol v1 is the only revision and has no compatibility
layer, so a frame change is a breaking change: update every daemon and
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

