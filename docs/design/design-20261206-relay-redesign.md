# Agent Relay redesign (2026-12-06)

The owner authorized a full redesign where needed, without requiring the existing implementation structure to be preserved. The scope is the Go daemon and its boundary with Orca. The Cloudflare Worker and `protocol/` already provide a workable contract. Change them only as needed.

## 1. Weaknesses observed in live runs

Most live failures came from coupling the daemon to the Orca CLI execution context and mailbox.

| Symptom | Observed cause |
|---|---|
| `no_active_sender_terminal` | Orca CLI requires a sender terminal or session. |
| `consumer_fenced` | If the daemon inherits an Orca agent session, Orca treats a different `--from` as another caller. |
| `--on <host>` required | The target Bot runs on another computer (`orca.sbx`). `--to bot:<uuid>` alone cannot reach it. |
| Reply does not arrive | The Bot replies through Orca's normal response path. Reading it requires polling the terminal handle's mailbox. |
| Terminal-only mailbox warning | Delivery is no longer guaranteed when the terminal closes, making the mailbox unsuitable for continuous operation. |

Both delivery and reply retrieval depend on the CLI's terminal, session, and mailbox context. That dependency belongs at the Orca boundary.

## 2. Target architecture

```text
MCP client (such as Muse)
      │ Remote MCP (Access authentication)
      ▼
Worker + DO (protocol/ frame contract, retained)
      │ WSS (device Access Service Token)
      ▼
daemon
  ┌──────────────────────────────────────────────────────┐
  │ relay.Engine (pure state machine, depends on ports)   │
  └──────────────────────────────────────────────────────┘
        │ DeliveryPort            │ ReplyPort              │ StatePort / Clock
        ▼                         ▼                        ▼
  OrcaCliAdapter            McpToolReply              File store (outbox)
  (Orca-specific behavior)  (Bot replies via tool,
                             mailbox fallback)
```

### 2.1 DeliveryPort

- The contract is `Deliver(ctx, Delivery) (Receipt, error)`. `Delivery` carries the relay message ID, device and Bot destination, and body. It has no Orca-specific fields.
- `OrcaCliAdapter` handles Orca-specific behavior.
  - Supply `--from` with the terminal handle and, when `--sanitize-orca-env` is set, remove inherited variables such as `ORCA_AGENT_SESSION_ID`.
  - Resolve `--on <host>` first from `bot list`, or learn it once from the rejection if the list gives no host.
  - Classify `no_active_sender_terminal`, `consumer_fenced`, required `--on`, and timeouts.
- Pin these behaviors with a fake as described in §2.4.

### 2.2 ReplyPort and the primary reply path

Move mailbox polling to the fallback path and make Local MCP the default.

- **Primary.** The Bot replies through the daemon's Local MCP `send_message` tool using `reply_to`. This supports continuous operation without a terminal or mailbox.
  - The daemon registers the tool on the target Bot using idempotent `bot tools add`. Log a warning and retry at the next snapshot on failure. Registration updates Bot configuration. The tool is available to sessions that start after registration. Existing delivery rules still choose the destination session.
- **Fallback.** Poll the mailbox for Bots or environments that cannot register the tool and for existing sessions that have yet to see it. Poll only when `--orca-mailbox` is set.
- Record the reply path as `via: mcp_tool | mailbox` on the message.

### 2.3 State and idempotency

- `relay.Engine` keeps only the state machine `accepted → queued → dispatching → delivered → reply_received`, with `failed`, `expired`, and `unknown` for failure outcomes. The transition function is pure and holds no port.
- Apply the same message ID and idempotency key rules as the Worker for retries and duplicate detection.

### 2.4 Local tests

- Reproduce `no_active_sender_terminal`, `consumer_fenced`, required `--on`, and terminal-only mailboxes with `OrcaCliFake`. Verify adapter recovery, including environment cleanup, one retry, and host learning.
- Use fakes for replies through both MCP and mailbox. Verify that each reaches the Inbox and a duplicate reaches it only once.
- Reserve live checks for real Access JWTs and the Muse Connector.

## 3. Migration sequence

Keep tests passing at the end of each step.

1. Declare `DeliveryPort` and `ReplyPort`. Move Orca-specific behavior to `OrcaCliAdapter` with the same observable behavior.
2. Add fake CLI failure tests for `consumer_fenced` environment cleanup, `--on` learning, and timeouts.
3. Make tool replies primary. The daemon registers the tool and polls the mailbox only with `--orca-mailbox`.
4. Make sender configuration (`--orca-from`) independent of mailbox configuration (`--orca-mailbox`).
5. Update the README to recommend tool replies for continuous operation.

## 4. Contracts retained

- Frame contract in `protocol/` and Worker state, including `queued → dispatching → delivered`, the Inbox, and idempotency.
- Worker Access authorization with `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP`, and `RELAY_MCP_ADMINS`.
- One daemon per registered device and dynamic Bot discovery from Orca.
