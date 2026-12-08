# Technology choices for the Worker and local daemon (2026-12-06)

Scope is `orca-remote-mcp-muse`. Following dev-skills' `principle-choose-the-stack-on-evidence`, compare configurations that meet the product and runtime requirements. Evaluate guarantees and upkeep, verification and fix cost, performance, distribution, integrations, and change, audit, and operations cost. Treat the existing JS and Node code as a prototype pending agreement. Rebuild after agreement.

## 1. Requirements

### Cloudflare Worker

1. Run on Cloudflare Workers with a SQLite-backed Durable Object.
2. Provide MCP Streamable HTTP, including OAuth 2.1 metadata and token validation.
3. Validate Cloudflare Access Service Tokens and JWTs.
4. Persist state in the DO's SQLite storage and hold connections with WebSocket Hibernation.
5. Deploy with `wrangler` and run tests locally.

### Local daemon

1. Run continuously on Windows and Linux without a VPN.
2. Require no installed runtime. Prefer one binary if possible.
3. Launch Orca CLI with an executable and argument array. Do not concatenate shell commands.
4. Provide a WSS client with reconnection, heartbeats, and expiry.
5. Provide a loopback-only Local MCP server.
6. Run under Windows Services or systemd.
7. Store Service Tokens in the OS credential store and keep them out of logs.

## 2. Observed facts (2026-12-06)

| Item | Result |
|---|---|
| Workers test tooling | npm provides `@cloudflare/vitest-pool-workers` 0.23.0, `miniflare` 4.20260730.0, and `wrangler` 4.171.0. |
| Workers language support | JS and TS have primary support, including DO SQLite, the OAuth provider, and test tooling. The official `cloudflare/workers-oauth-provider` is in TS. Rust uses workers-rs, and Python support has limits. |
| TS MCP SDK | `@modelcontextprotocol/sdk` 1.32.2 |
| Go MCP SDK | `github.com/modelcontextprotocol/go-sdk` v1.9.0 (2026-11-17) |
| Rust MCP SDK | `rmcp` 3.12.1 (2026-12-02) |
| Cross-compilation | Go uses one command with `GOOS=windows`. It produced a 1.8 MB executable here. Rust requires adding a target. MinGW is available. |

## 3. Worker comparison

| Criterion | TypeScript | Rust (workers-rs) | Python |
|---|---|---|---|
| Platform fit | First-class DO SQLite, OAuth provider, and Vitest integration | workers-rs with custom integration for DO SQLite and OAuth | Limited. No first-class DO or OAuth support. |
| Guarantees | Strong static types. Parse Access JWTs, device tokens, and MCP inputs at runtime boundaries. | Strongest, with Option, Result, and enums | Weak |
| Verification cost | `vitest-pool-workers` exercises real DOs, WebSockets, and authentication. | workerd plus custom test tooling close to production | Same as Rust |
| Distribution and operations | Deploy a bundle | Same | Same |
| Integrations | First-class MCP, OAuth, and Access support | rmcp for MCP. Implement an OAuth provider equivalent. | Limited |
| Change and audit cost | Lowest | Higher | Higher |

**Decision: TypeScript.** First-class platform and authentication support reduce integration work, and realistic test tooling reduces verification cost. Rust's stronger guarantees do not justify building the SQLite, OAuth, and test integrations here. Revisit if authorization becomes complex enough that excluding invalid states through types becomes the main concern. After agreement, migrate the JS prototype to TypeScript and require boundary parsing.

## 4. Local daemon comparison

| Criterion | Go | Rust | TypeScript (Node / SEA) |
|---|---|---|---|
| Guarantees | Static types with nil and error values. `-race` detects races at runtime. | Strongest, with ownership, enums, and Result | Static types without runtime guarantees |
| Upkeep | Low, with the standard library and a few dependencies | High, with async lifetimes and TLS and WebSocket choices | Medium, with many dependencies |
| Verification cost | `testing`, `-race`, and MCP SDK v1.9.0 | Types reduce the cost. Async deadlocks remain possible. | Vitest and similar tools |
| Performance | Small differences for a long-running process. Startup measured 1.5 ms. | Similar | Startup measured 59 ms. |
| Distribution | One binary. Windows cross-compilation verified with one command. | One binary. Add a target for Windows. | Runtime and node_modules |
| Integrations | MCP SDK, one external WebSocket dependency, and standard library TLS | MCP SDK, tokio, and rustls | MCP SDK and ws |
| Operations and secrets | Straightforward OS service setup. Manage credential files with mode 0600. | Similar | Requires a service wrapper |

**Decision: Go.** A single binary avoids installing a device runtime. An official MCP SDK covers the integration. Go has the lowest upkeep for a small, I/O-bound service that launches a CLI. Rust's stronger guarantees do not justify the cost of async and TLS upkeep and Windows cross-compilation setup. Revisit Rust if the message state machine grows and actually admits invalid states that types could exclude.

Discard the Node prototype to avoid two implementations. `daemon/README.md` records the behavior to preserve during the port, including resolution, sending, ACKs, and reply correlation.

## 5. Verification before agreement

1. **V1. Can an Orca Bot call Go Local MCP?** Start a minimal Go MCP server on loopback. Register it with your Bot using `bot tools add <command>`, have the Bot call the tool once, and check the result. Determine whether Orca accepts stdio, HTTP, or both.
2. **V2. Do DOs with SQLite and WebSocket Hibernation run locally in `@cloudflare/vitest-pool-workers`?** Install Wrangler. Run three tool calls and a reconnection locally, without deploying.
3. **V3. What does Muse support?** Check whether Custom Connector supports OAuth 2.1 with dynamic client registration and whether it can send Access Service Token headers. This requires a Muse account and owner confirmation or a live test.
4. **V4. How should Windows run the daemon?** Test starting the single binary with Task Scheduler or Windows Services and storing secrets with DPAPI or Credential Manager on a real Windows host.

V1 and V2 can run in this environment. V3 and V4 need the owner's environment.

## 6. Implementation status

Pause implementation until agreement. After agreement, apply the V1 and V2 results and rebuild the Worker in TypeScript and the daemon in Go.
