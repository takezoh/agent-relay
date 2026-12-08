# Plan for connecting Muse and Orca Bots (2026-12-06)

Source: `orca-remote-mcp-muse-handoff-20261206.md`, a design handoff written before implementation or connectivity testing. This document records the source's Phase 0 contract checks against Orca 1.4.286 and the resulting changes to the plan.

## 1. Live observations (Orca CLI 1.4.286, 2026-12-06)

| # | Check | Result |
|---|---|---|
| F1 | Bot discovery and stable IDs | `orca bot list --json` returns `bots[]` with `id` (UUID), `name`, `agent`, `paused`, `linked`, `specialty`, `chats{count,home,current}`, and `self`. Each Bot has a stable UUID, so the proposed internal key works. |
| F2 | Direct CLI delivery | `orca orchestration send --to bot:<name> --type handoff --subject <s> --body-file <f> --json` succeeded and returned `{"ok":true,"result":{"messageId":"msg_94a0b5e1835c",...}}`. Orca delivered through the Bot's normal receive path. It created a chat, and the Bot received the body and responded. |
| F3 | Self-delivery | `--to bot:<self>` rejects delivery to the running Bot's current chat with `already in that chat`. Adding `--chat new` succeeds. The daemon targets another Bot, so it needs no special case in normal operation. The test needs `--chat new`. |
| F4 | Reply correlation | The sender receives a response containing `botAnswer` and a `requestId` matching the sent `messageId`. The source had left standard reply routing for external senders open. Orca CLI sends within Orca return correlation, and F9 confirms it for a plain shell comparable to the daemon. |
| F5 | MCP tool scope | The CLI provides per-Bot `bot tools`, `bot tools add`, `bot tools rm`, and `bot tools connect`. These cover the Bot's own tools and those inherited from Claude Code or Codex. The 419-command schema has no host-wide MCP configuration command. |
| F6 | Delivery meaning | `send` reports acceptance. The Bot has the request and sends its completion separately as the response in F4. |
| F7 | UUID destination | `--to bot:<UUID>` works. Sending to Developer's `c915bfa1-c423-4deb-96f3-3552d45f0222` with `--chat new` returned `msg_0219ae473770`. Names need not be unique. |
| F8 | Delivery to an idle Bot | The coordinator verified that sending without `--chat` reaches the recipient's Home chat (`msg_9ad53030c63c`) and wakes an idle Bot. The Bot responded within tens of seconds. Orca attached the sender session handle to the mail independently of the body. Delivery during the active turn of a running Bot was untested. |
| F9 | Correlation from a plain shell | A terminal created with `orca terminal create` had `ORCA_TERMINAL_HANDLE` but no agent session. It sent to the UUID in F7. About a minute later, its terminal mailbox received `msg_5d74b9d681cb` with `payload.requestId` equal to `msg_0219ae473770`, the same `thread_id`, `botAnswer`, and `from_handle` set to the recipient Bot's `orca_session_id:...`. Correlation works outside agent sessions. |
| F10 | Accepted `--from` values | An agent-session-bound process must use its own `--from orca_session_id:<uuid>`. Other handles get `consumer_fenced`. A process without `ORCA_*` identity gets `no_active_sender_terminal` and must supply its terminal handle. A plain shell accepted arbitrary sender values such as `term_9999…`, `terminal:abc123`, `run:…`, `dispatch:…`, and `daemon`, with errors occurring only in destination resolution. Treat the handle as a claim without authentication. |
| F11 | `bot tools add` idempotency | `~/.orca/bots/<name>/.orca/bot-tools.json` stores `{"servers":[…]}` keyed by name. Repeating the same name and source fails with `runtime_error` / `data.botFailure.code="toolNameTaken"` without creating a duplicate. A different name can reuse the same source. Orca checks URL reachability (`Can't reach this app.`) and accepts command sources without checking that they work (`node -e 0` succeeded). |
| F12 | `bot create --template` fields | Templates have `id, category, name, line, firstChat, mascot, watches, does, reports, connectors, schedules, events, skills, example`. `connectors` are OAuth services and `skills` are bundled skills. Templates cannot carry MCP tools. `bot create` proposes a card and creates the Bot only after the owner clicks it. |

## 2. Changes to the source plan

1. Orca 1.4.286 cannot configure host MCP once for every Bot (source §5 and §11 Phase 0). `bot tools add` adds a Bot-owned tool once per new Bot.
   - Options considered were adding tools to `bot create --template`, idempotent `bot tools add` when a new Bot appears, or putting reply instructions in the body without adding the daemon as a tool (source §6). The daemon can list Bots, and registration modifies Orca configuration without requiring individual registrations in an external system.
   - Use automatic registration as the default. Combine it with templates if supported. Avoid manual setup per Bot.
2. F4 and F9 suggest a direct reply path. The daemon sends, retains the ID for `requestId` correlation, and writes the matched reply to the Remote Inbox. The Bot can reply without an MCP round trip. The plain-shell test in F9 verified correlation for a daemon-like sender.
3. Test `bot:<name>` and stable UUID destinations. Use device ID plus Bot UUID for uniqueness across devices, even when names repeat. Use the UUID for delivery, as verified in F7.
4. The Worker, DO, and daemon must not authorize by claimed sender handle (F10). The daemon uses its terminal handle only to receive correlated replies.
5. Templates cannot pass on tools (F12). Run `bot tools add` when discovering a new Bot and treat `toolNameTaken` as already registered (F11).

## 3. Architecture

```text
Muse, Pi Durable, or another MCP client
        │ Remote MCP (OAuth)
        ▼
Cloudflare Worker + Durable Object (SQLite) + WebSocket Hibernation
        │ WSS (device Service Token)
        ▼
Local daemon (one per device, no LLM)
   ├─ WSS client (reconnection and heartbeats)
   ├─ Orca CLI adapter (bot list / orchestration send / bot tools add)
   ├─ Local MCP server (localhost, receives send_message(reply_to) calls from the Bot)
   └─ Small outbox for retries and deduplication, separate from the Bot inbox
        ▼
Orca Runtime (source of truth for Bot inventory, reception, and execution)
```

Register devices. Discover Bots dynamically from Orca, cache the inventory with a TTL, and resolve destinations again at delivery. Bots use their existing Orca mailboxes.

## 4. Phases and completion criteria

### Phase 0: Orca checks

- [x] Orca version, Bot inventory JSON, and stable IDs (F1)
- [x] Direct CLI delivery from a normal process (F2, F3)
- [x] Tool registration scope (F5)
- [x] `--to bot:<UUID>` works without relying on unique names (F7)
- [x] Delivery to another idle Bot wakes it (F8, verified live by the coordinator)
- [ ] Delivery during an active Bot turn, to corroborate F3. This wakes another Bot and requires owner agreement.
- [x] Correlation from an external daemon-like process (F9, reply with `requestId` in the terminal mailbox)
- [x] Tool setup for new Bots (F11, F12). Templates cannot carry tools. `bot tools add` uses a name key. Treat `toolNameTaken` as already registered.

Delivery during an active turn is the only pending Phase 0 check. Phase 1 can proceed because the daemon sends to another Bot's Home chat. Self-delivery alone needs `--chat new`.

### Phase 1: Cloudflare and Remote MCP

Use a Worker with one SQLite-backed DO. Expose `list_devices`, `list_bots`, `send_message`, `list_messages`, `get_message`, and `get_message_status`. Authenticate devices with Service Tokens and connect from Muse Custom Connector over OAuth. Exercise dispatch, ACK, and reply with a simulated daemon in Node or Go.

The prototype placed the Worker and SQLite-backed DO in `worker/`, with pure functions in `src/core/*`, and the Node WSS client and Orca CLI adapter in `daemon/`. It was not deployed. Local `npm test` ran `node --test worker/test/ daemon/test/` with 96 cases. Go was planned for the daemon, but the environment was offline with an empty module cache and could not fetch `golang.org/x/net` or `gorilla/websocket`. The prototype used Node 26's global `WebSocket` with no dependencies. See `daemon/README.md` for the decision and behavior to preserve in the Go port.

### Phase 2: Local daemon

Build the WSS client, CLI adapter, and Local MCP in Go. Send snapshots from `bot list --json` and resolve the UUID again at delivery. Verify two devices, same-name Bots, Bot deletion and renaming, daemon restart, and an offline PC.

### Phase 3: Asynchronous reception

Use Muse's `list_messages` as the baseline. Assess wake-up separately based on client capabilities before promising support.

**MVP acceptance criteria (source §11).** Muse discovers a device and a Bot added in Orca without registering the Bot separately. Muse sends a request, the Bot receives it through Orca's normal path, and the remote client retrieves the reply. The architecture adds no VPN, remote VPS, Orca Cloud dependency, or custom Bot mailbox.

## 5. Decisions before implementation

- Daemon language, distribution, and per-OS service setup. Go is the working assumption because it supports one binary, Windows and Linux, and operations like the existing credproxyd. Use `principle-choose-the-stack-on-evidence` to decide.
- Cloudflare account, Worker name, DO partitioning, and pricing plan.
- How to tell Bots the reply convention. Options are the message body, tool description, or Bot SOUL.
- Repository placement, either a new repository or a module in an existing personal repository. The source requests an independent project.
