# Generic UX parts and Agent Briefing, a BFF MCP over Weave and the relay (2026-12-24)

Status (2026-12-25): the owner took the recommendations of §0.2, and every
change planned here is deployed: `relayd` from agent-relay main through #14 on
the Orca computer, and the server (its own repository; deployed under its
former name, renamed Agent Briefing on 2026-12-26, §1.1) through its #12. P0
gave outcome B. The owner confirmed in production that the views render and
that batch answering reaches the bots; seen time and P4 (Weave) show Weave's
lanes. Weave as deployed is its Item Worker (F18): §5.2, §5.4 and §6.6 follow
it, not the earlier server F15 describes. A running worker that waits on the
owner reaches DependencyBoard's owner lane (F20, §5.4), every view keeps its
result under a size budget (F21, §6.3), the view is made for narrow widths and
the other hosts (F21–F23, §6.1), and Weave work a bot handles is placed by
that bot's Orca item, because Weave's Item store has no collaborations (F19,
§5.4). A Claude Project chat draws no view (F24); there the owner reads and
answers the questions in the tools' text (§6.3), did so for a real bot on
2026-12-25, and decided that text is enough in a Project: the board gets no
browser page (D2). On 2026-12-26 the owner approved the conversation-first
screen for 「いまどうなっている？」 (§5.7) and renamed the server Agent Briefing
(§1.1). Agent Briefing runs as its own Worker, deployed from its main through
#15, that screen included; the Worker under the former name, its domain and its
Access applications are deleted. On 2026-12-27 the owner decided that an answer sent from the screen needs
no approval page, while a Project keeps it (D1): implemented and tested, not
deployed (§6.8). What is still open is listed in §6.8.

Scope, in the order the request lists it: (a) the tools the relay's Orca device
adds, (b) the ViewSpec schemas of four generic UX parts and the AppBridge they
talk through, (c) Agent Briefing's configuration, authentication and
implementation plan. Facts carry an `F` number and their source (§2.1);
inferences carry `I` (§2.2); what nobody has checked carries `U` (§2.3).

## 0. Conclusion and the owner's decisions

### 0.1 Conclusion

1. **Split as discussed.** Weave is the data layer and the relay is the Agent
   connection layer; Agent Briefing is its own MCP server, a thin Cloudflare Worker
   (BFF) in a new repository, like slack-relay. Weave gets no relay dependency.
   The BFF keeps no business data: every view is read fresh. It stores only
   its Weave OAuth token and one "last seen" time per view (§6.5).
2. **The Orca device adds four device tools** (§4): `list_items`, `get_item`
   and `get_worker` read bot items, Needs-you questions with their options,
   and worker state through the Orca CLI; `decide` passes the owner's answers
   to Needs-you questions to the bots. `decide` freezes the answers in Agent
   Auth; the daemon itself watches that approval and sends the answers once the
   owner approves, whether or not the conversation is still open. It is safe
   for any caller and does not rely on a host hiding a tool. Answers the owner
   sends from Agent Briefing's screen go through a fifth tool, `answer`, which
   sends at once without an approval and which the device accepts only from
   Agent Briefing's verified identity (D1, 2026-12-27). The daemon also
   remembers which questions it has answered, through either tool, so a
   question is not decided twice through the relay (an answer typed in Orca
   itself is outside that record, §4.2).
3. **Four parts, one contract** (§5), and a fifth for 「いまどうなっている？」
   (NowView, §5.7): one screen of what the owner decides, what stands still
   and what changed, drawn from a short composition the model writes over the
   facts, while everything the owner answers comes from the sources. HorizonMatrix, DecisionDeck,
   DependencyBoard and BatchTriageList render a domain-neutral ViewSpec and
   reach the host only through AppBridge, whose six calls map one-to-one onto
   MCP Apps messages. No ViewSpec carries a count or a percentage: state is
   words and tones.
4. **No streaming is needed.** "Streamable HTTP" is the name of MCP's HTTP
   transport, not an obligation to stream: a server may answer every `POST`
   with one `application/json` body, and sessions are optional (2025-11-25) or
   gone (2026-07-28) (F14). Every call here returns well within the relay's
   30 s tool timeout: a read costs one Orca CLI call per bot (about 0.5–0.7 s,
   four at a time, F9), and no call sends a decision while it waits, because
   the daemon sends in the background (§4.2). The UI refreshes by calling a
   tool, so `POST /mcp` answers JSON, holds no session, and answers `GET` with
   405 (§6.2).
5. **Where it renders** (§6.1): Claude on the web, Desktop and mobile renders
   MCP Apps from a custom connector (F12); ChatGPT, VS Code and others do per
   the client matrix (F13), and the owner does not use ChatGPT. Claude Code
   does not, nor does a Claude Project chat, which runs as Claude Code (F24),
   so there the tools answer as text, which the owner decided is enough.
6. **Gaps the sources have** (§7): no source stores item-to-item prerequisite
   edges (Weave has containment only, Orca has links to workers and PRs; F15,
   F8); only work a bot handles joins a Weave action to an Orca item, through
   the `references` the bots write in the action's metadata (F19); the Orca CLI has no
   "answer as the owner" command, so a decision reaches a bot as a hand-off on
   its item (F10), and whether that clears Needs you is unverified (U1).
7. **Order of work** (§6.8): relay daemon reads, then `decide` with Agent
   Auth, then Agent Briefing with Orca data, then the Weave adapter, then deploy
   and host checks (owner steps).

### 0.2 What the owner decides

Terms used in the table: a **commit** is one sending of the owner's answers to
one or more questions: the owner pressing 送る (Send) after picking them on the
screen (NowView, DecisionDeck with one question per card, or BatchTriageList
with many questions as rows), or the model sending the answers the owner gave
in words; the **Agent Briefing connector** is the Agent Briefing server added
to a host such as Claude.

| # | Decision | Recommendation | Consequence of the other choice |
|---|---|---|---|
| D1 | What makes a decision the owner's before it is sent | **The owner's press of 送る on Agent Briefing's screen, for answers sent from the screen; an Agent Auth approval per commit for answers the model sends** (the owner's decision of 2026-12-27, 「画面から送る答えの承認ページをなくす。Project では承認ページを残す」; until then an approval for every commit). On the screen the owner picks, reads the list of picked answers above 送る, and presses it; the bots get the answers at once and no page opens. What it costs: no approval page to stop a wrong press, and a sent answer cannot be taken back. What keeps a model from it: the send tool is app-only, so a host keeps it from the model (F11, F24); a call without the one-time key only the screen receives in `_meta` is refused (§6.3); and the device accepts such a send only from Agent Briefing's verified identity (§4.2). A server cannot prove that a call came from the view (F11), so the host keeping both the tool and the key from the model is trusted. Where no screen is drawn (a Project, F24) and whenever the model sends, each commit opens the approval page in a browser signed in to Access, within 15 minutes (F7), and the daemon sends on approval without the owner coming back (§4.2). | An approval for every answer, the screen's too (the decision until 2026-12-27): each screen commit leaves Claude for a browser. Accepting any `decide` call from Agent Briefing's Agent: one tap applies, but any model that holds the connector, and any host that ignores `visibility`, can answer Needs-you questions as the owner (I1); the screen's path keeps that risk only for a host that both lists an app-only tool to the model and hands it `_meta` (§7). |
| D2 | A Web URL besides the MCP App in the first version | **No.** Claude renders the MCP App on web, Desktop and mobile (F12). Where it draws no view, a Project chat (F24), the owner decided on 2026-12-25 that the tools' text is enough: the board gets no browser page. | A second Access application, REST routes with CSRF checks, and a second front door to the same `decide` gate. |
| D3 | Where DependencyBoard's lines come from | **Only edges the data already has** (Weave parent → child). The board's content is the "who must act next" lanes. | Prerequisite edges need a new field in Weave (a Weave change) or hand-made edges nobody keeps current. |
| D4 | Writes to Weave from Agent Briefing in the first version | **None; Weave is read-only.** | Weave records the BFF's writes as the shared AI actor, and its acceptance is not proof of human approval (F15); a human-approved Weave write needs a second Agent Auth consumer. |
| D5 | Start implementation | **Yes, in the order of §6.8**, with Agent Briefing in a new repository. | — |

## 1. The request and the directions from the discussion

### 1.1 The owner's words and where each is answered

| Owner's words (quoted) | Answer |
|---|---|
| 「どんなプロジェクト・タスクがあり、何が進んでいて何が止まっているのかなどを可視化する。数やパーセンテージを知りたいわけではない。タスク管理、プロジェクトマネジメント、経営マネジメントが目的。」 | HorizonMatrix (what exists, by horizon, and what changed), DependencyBoard (what is stopped and who must act), DecisionDeck and BatchTriageList (what waits on the owner). Rule R1 forbids counts and percentages (§5.1). |
| 「Weave はデータ層として使う。Weave のUXは使わない。 単一HTMLではなく、UX のモックを作って」 | Weave is read through its MCP tools only (§6.6); none of Weave's UI resources is used. |
| 「これを Claude Plugin や Claude Projects, Duet などで作れる？ Relay で Orca Bot などと接続する」 | §6.1. Orca bots are reached through the relay's Orca device (§4). |
| 「MCP App としてUXを提案して」 | §5 and §6: an MCP App (`ui://` resource, `_meta.ui.resourceUri`). |
| 「UXを部品として一般化し使いまわせると良さそう。」 | Four domain-neutral parts over one ViewSpec contract (§5). |
| 「Weave や Relay をデータやツールとして扱い、 UX/UI の MCP として分けた方がよい？」 | Yes (C1, §1.2). |
| 「ＢＦＦの場合どんな形で作る？ Slack Relay 的な感じ？」 | Like slack-relay: one Worker, stateless `POST /mcp`, Access in front, a relay device inside (C3, §3, §6). |
| 「そもそも board にするのがUXとして適切なのか？」 (2026-12-25) | No: conversation first. 「いまどうなっている？」 gets one screen in the form of the mock the owner approved, answered on that screen (`read_now`, `show_now`, §5.7); the four parts stay and open on request. |
| 「これは Streamable である必要ある？」 | No streaming; the transport is still MCP's Streamable HTTP (§0.1 item 4, §6.2). |
| 「relay の orca device にツールを追加する前提で、この計画を ToolSmith へ委任する」 | §4. Today the Orca device declares no tools (F1). |
| 「ux という名前が適切ではない」 (2026-12-26) | The server is named Agent Briefing, the owner's choice: Worker and package `agent-briefing`, relay Agent `briefing`, resource `ui://agent-briefing/board`, Durable Object `BriefingState`, and the tools `submit_answers`, `answer_status` and `mark_seen`, formerly `ux_submit`, `ux_decision_status` and `ux_mark_seen`; the measurements in this document ran under those names. The renamed Worker was deployed as a new Worker with its own domain, Access applications, Service Token and Durable Object, so the seen times started over; the Worker under the old name, its domain and its Access applications are deleted. This document keeps its file name, which other records link to. |

### 1.2 Directions from the discussion: adopted or not

| Direction | Verdict | Reason |
|---|---|---|
| C1. Weave and the relay are data and tool layers; the views are a separate MCP (Agent Briefing) | Adopted | Weave's own UI is excluded by the owner; the relay adds no router operation per consumer (`docs/devices.md`: "A new device implements the same contract"); one such server can join Weave and Orca data, which neither source can. |
| C2. No relay dependency inside Weave | Adopted | The BFF joins the sources; Weave needs nothing from the relay. |
| C3. BFF as a thin Cloudflare Worker like slack-relay, with no system-of-record database | Adopted, corrected | slack-relay is not storage-free: its Durable Object holds a router socket, subscriptions and a vault (F6). The BFF needs one Durable Object for the Weave OAuth token (§6.5), but it needs no standing router socket, because it only calls and never receives (I2). |
| C4. Stateless `POST /mcp` answering `application/json` | Adopted | Allowed by both current revisions (F14); slack-relay already does it (F6). |
| C5. MCP App (`ui://`) and a Web URL from the same Worker | MCP App adopted; Web URL left to D2 | The owner asked for an MCP App; Claude renders it on mobile too (F12). A Web URL adds an auth application and a write path without a caller today. |
| C6. Domain-neutral parts render a ViewSpec and emit events through AppBridge | Adopted, corrected | The kit mock puts tool names and REST endpoints (`commitTool`, `webEndpoint`) into the ViewSpec (F17). Here the ViewSpec is presentation only: parts send opaque `ref`s, and the BFF decides what they mean and validates them. |
| C7. HorizonMatrix (axes × horizons, health, change since last view, inline ⇄ fullscreen) | Adopted | §5.2. "Change since last view" needs a stored time per view (§6.5); fullscreen depends on the host (F11, F12). |
| C8. DecisionDeck (one question per card, recommended option, `sendMessage`) | Adopted | Orca's `question.decisions[].replies[].recommended` is exactly this shape (F8). Choices accumulate and commit together, so D1's approval is one page per commit, not per card. |
| C9. DependencyBoard (dependency edges, blocker lanes by actor, bulk action) | Adopted in part | Lanes by actor have sources (F8, F15). Prerequisite edges have none (D3). The mock's bulk action drafts a message to a person, an outward send with no v1 caller; the v1 bulk action opens the owner lane's items in DecisionDeck. |
| C10. BatchTriageList (provisional marks, one `callServerTool`, `spec.actions[]`) | Adopted without `spec.actions[]` | In v1 the only write is `decide`, whose options come from each question; no target takes a uniform action such as "done" or "drop" (those would be Weave writes, D4). Rows carry their own options. |
| C11. Selection through `updateModelContext`; write tools with `visibility: ["app"]` | Selection adopted. The screen's send, `send_answers`, is app-only (2026-12-27); the model's `submit_answers` and `answer_status` are model-only, so the screen cannot call them | Visibility is enforced by the host (F11), and Claude Code hides an app-only tool from the model even though it draws no view (F24), so a Project chat commits with `submit_answers`, which waits for Agent Auth (D1). The screen's send has no approval behind it, so visibility is its first guard and the one-time key in `_meta` its second (§6.3); neither proves to the server that a call came from the view (F11). `mark_seen` stays app-only, so a model's call never moves "since last seen". |
| C12. Orca device tools: list and detail of bot items, Needs-you questions and options, running workers, reflecting owner-approved decisions | Adopted | §4. Needs-you questions arrive inside the item list (F8), so no separate tool. |

## 2. Evidence

### 2.1 Facts checked

| # | Fact | Source |
|---|---|---|
| F1 | The Orca device declares no tools: its `ToolCall` returns `host.ToolCallAnswer`, which answers `unknown_tool`. This matches the requester's `get_device_tools` measurement on 2026-12-24 (no tools). | `daemon/internal/devices/orca/device/device.go`, `daemon/internal/host/tools.go` |
| F2 | Device tools: declared in `hello.tools` / `tools_snapshot`; `call_device_tool` needs the device connected; timeout 1–120 s (30 default); at most 16 waiting calls per device; result at most 256 KiB; any declared Agent may call and the device sees `caller`; the relay never repeats a call, and a caller may retry with `request_id`. | `protocol/README.md` "Device tools" |
| F3 | The edge sets the principal `machine` on every `/device/*` route, and the MCP mounts' router link sets `human`. `requiresHuman` therefore admits any call through `/muse`, `/duet` or `/dots/mcp`, including one the model makes. | `server/src/edge/index.ts`, `server/src/mounts/mcp/host.ts` (`openLink`), `server/src/router/app/ops.ts` |
| F4 | `call_device_tool` is an Agent operation. `/device/frames` takes only `call` frames, so a device reached only over HTTP cannot declare an Agent; a socket `hello` can. The router keeps a declared Agent in its store after the socket closes, an HTTP frame refreshes the device's `last_seen`, and a device with no frame for the grace period (600 s by default) is deleted with its Agents. | `server/src/router/app/ops.ts`, `server/src/router/domain/policy.ts` (`carriesOverHttp`), `server/src/router/worker/durable-object.ts` (`deliver`, `maintain`), `server/src/router/worker/store.ts` (`touchDevice`, `deleteDevice`), `protocol/README.md` |
| F5 | The daemon answers a `tool_call` inside its socket read loop; the loop's comment says it must not wait. | `daemon/internal/host/host.go` (`onFrame`), `daemon/internal/transport/client.go` |
| F6 | slack-relay: one Worker; `POST /mcp` is "MCP Streamable HTTP, stateless, JSON responses only", verified with Access; its `SlackDevice` Durable Object holds a router WebSocket with an Access service token and declares no Agents; workspace changes run only from Agent Auth's frozen operation, "never from `requiresHuman`". | slack-relay `src/mcp.ts`, `src/device.ts`, `AGENTS.md`, `README.md` |
| F7 | Agent Auth freezes `tool`, `input` (at most 8192 characters), `approver` and expiry; the human token needs the human-only audience and a verified email; the first decision wins; a request lives at most 15 minutes; the consumer must execute the frozen operation. Machine API: create, read result, complete. Once `expiresAt` has passed, an approved request reads as `expired` and no longer returns its operation, and `executeApproved` executes nothing; completing a request that was approved is accepted until its 24-hour retention ends. | agent-auth `README.md`, `client/index.ts`, `src/approval/state.ts` (`statusOf`, `completeRecord`, `MAX_INPUT`) |
| F8 | Orca CLI 1.4.321 has `bot item` with `add`, `list`, `show`, `set`, `comment`, `done`, `cancel`, `link`, `reassign`. `item list --json` items carry `number`, `title`, `status`, `assignee`, `doneMeans`, `question{eventId, text, gist, decisions[{question, replies[{label, recommended}]}]}`, `wait{text, at}` (what a Waiting item waits on, and since when), `links[{kind, state, title, startedAt, settledAt, pr}]`, `version`, `lastEventId`, `createdAt`, `updatedAt`, `closedAt`. `item show --json` adds `events[]` (`made`, `linked`, `status` from → to, with times). `orchestration worker-show --json` gives `state`, `stage`, `liveness`, `waitingOnHuman` (a string; `unknown` on both a live and a settled worker, see F20), and `activity`, `lastActivity` (`just now`) only while the worker is live. Open statuses are Needs you, In progress, Waiting, Planned. | `orca bot item --help`, `orca agent-context --json`; read-only runs on the Orca computer |
| F9 | With every `ORCA_*` variable removed (the daemon's situation), `bot item list --bot <name> --json`, `bot item show <n> --json` and `orchestration worker-show --dispatch <id> --json` succeed in about 0.5 s each. `item list` without `--bot` is refused ("Name the bot with --bot"). Bots on a paired server need `--environment <server>` (about 0.7 s), the `server.on` value of `bot list --json`. Item numbers are per computer. | read-only runs on the Orca computer, in a subshell after unsetting every `ORCA_*` variable, timed with `time` |
| F10 | The owner answers a Needs-you question "with a quick reply or in their own words, as a normal comment". No CLI command answers as the owner (checked against the summaries of all 455 commands that `orca agent-context` reports). To "pass on your owner's decision", an agent sends `orchestration send --to bot:<id> --type question\|handoff --item <n>`; the mail lands in the chat that owns the item, and every bot "runs as your owner". | `orca bot item set --help`, `orca agent-context --json` (`orchestration send` notes) |
| F11 | MCP Apps (spec 2026-01-26; SDK `@modelcontextprotocol/ext-apps` 2.2.0): a `ui://` resource of type `text/html;profile=mcp-app` read with `resources/read`; tools link it with `_meta.ui.resourceUri`; `visibility` defaults to `["model","app"]`; a host MUST NOT list app-only tools to the model and MUST reject app calls to tools without `"app"`; a host without MCP Apps treats the tool as plain, so tools MUST return meaningful `content`; the view may call `tools/call`, `resources/read`, `ui/open-link`, `ui/message`, `ui/request-display-mode` and `ui/update-model-context` (each update replaces the last and reaches the model in later turns); display modes `inline`, `fullscreen`, `pip`; without a declared CSP the host allows no network connections. Servers SHOULD check the client's capability before registering UI tools. A tool result's `_meta` is "additional metadata … not intended for model context", a best practice, not a MUST; the view receives the whole result, `_meta` included (`ui/notifications/tool-result`, and `callServerTool`'s answer). Nothing in a `tools/call` marks it as coming from the view. | ext-apps `specification/2026-01-26/apps.mdx` (Visibility; Tool results, Best Practices; re-read 2026-12-27), `package.json`, `dist/src/spec.types.d.ts` |
| F12 | Claude: an MCP App needs a remote server added as a custom connector; on the web and Desktop a view is inline, in the side panel (reported as `fullscreen`) or full screen; on mobile an inline card renders full width; Claude acts on a `ui/message` only with the user's agreement; a view's `callServerTool` to its own server runs without a prompt to the user; a tool marked as a global entry point lets people open the app from the Artifacts page and pin it. In custom connectors the side panel, entry points, app tools (tools a view registers for Claude to call, which this plan does not use) and embedded websites are not available in every organization; inline rendering carries no such condition. | claude.com/docs `connectors/building/mcp-apps/` getting-started ("Organization access"), design-guidelines, display-modes, send-messages, app-tools, entry-points |
| F13 | Client matrix (community-maintained, revision of 2026-12-21): MCP Apps in Claude (web), Claude Desktop, VS Code GitHub Copilot, Microsoft 365 Copilot, Goose, ChatGPT, Cursor, Glean; Kiro partial; Claude Code not. | modelcontextprotocol `docs/extensions/client-matrix.mdx` |
| F14 | Transport. 2025-11-25: the server MUST answer a request with `text/event-stream` or `application/json` and the client MUST accept both; a session id is optional. 2026-07-28: no sessions and no `initialize`; capabilities travel in each request's `_meta`; `server/discover`; a legacy client's `GET` gets 405; a modern client that gets a 400 without a modern error falls back to `initialize`. | modelcontextprotocol `docs/specification/2025-11-25/basic/transports.mdx`, `2026-07-28/changelog.mdx`, `2026-07-28/basic/transports/streamable-http.mdx` |
| F15 | Weave as first read, superseded by F18 for its tools and data: Remote MCP and HTTP API behind Access, separate MCP and browser audiences, owner email required; MCP callers are one shared AI actor; it serves 2026-07-28 and the 2025 revisions on one endpoint. Reads: `list_actions`, `query_actions`, `list_perspectives`, `query_perspective`, `get_changes`, `list_recent_changes`, `list_collaborations`, `list_assigned_collaborations`. Actions have lifecycle `active/on-hold/completed/dropped`, `due_at`, `defer_until`, `project_id`, `parent_id`; projects have name, description and parent. "There is no … dependencies table … Action relationships are parent-child containment only." Collaborations carry `next_actor` (`user` or `external`) and the reason `waiting_on_you`; acceptance "is not … proof of human approval". | syntoria-weave `ARCHITECTURE.md`, `docs/technical/mcp-api.md`, `docs/technical/data-model.md`, `docs/technical/access-deployment.md` |
| F16 | The relay's MCP routes use Access as the OAuth server: client OAuth with dynamic client registration and one allowed callback URI per client. | `docs/operations/deploy-cloudflare.md` |
| F17 | The three reference mocks (an MCP App host mock, a UX kit with switchable adapters, a command board) define the AppBridge as `updateModelContext`, `callServerTool(tool, webEndpoint, payload)`, `sendMessage` and `requestDisplayMode`; their ViewSpecs carry `commitTool` and `webEndpoint`; their dependency edges are written by hand; their project lanes show policy, review date and condition, which no source stores as fields. | the artifact HTML each shared mock page frames, whose script defines the adapters and the bridge (read, not reproduced) |
| F18 | Weave as deployed (read 2026-12-25) is its Item Worker, which supersedes F15's server. On `/mcp` it publishes `open_items`, `list_items`, `list_item_comments`, `list_item_tags`, `list_item_perspectives`, `query_item_perspective`, `get_changes`, `get_item_operation`, `preview_item_change`, `apply_item_change` and `undo_item_change`, and answers "Unknown tool." to any other name. Actions and Projects are both Items (`type`), with `status`, `parent_id` (containment), `project_id` (explicit membership), `due_at`, `defer_until`, `created_at`, `updated_at`; a query's answer adds `is_deferred`. An unfinished Action without `project_id` is in the Inbox. A store holds at most 2,000 Items. The Item store keeps no collaborations: the migration excluded them. `get_changes` reads after an opaque cursor taken from a snapshot. | syntoria-weave `docs/technical/item-mcp-api.md`, `docs/technical/item-data-model.md`, `lib/mcp/item-dispatcher.ts`; the "Unknown tool." answer seen in production |
| F19 | How the bots record Weave work they handle. While a bot works on an Action it tags it `Waiting/AI`, and removes the tag once the result is back with the owner. A question to the owner is a Needs-you on the bot's own Orca item, and the Action's `## 状況` gets a `- 判断待ち:` line naming that item. The Action's `metadata` (JSON text, returned with every Item by `query_item_perspective`) holds `references`, one `{provider: "orca", bot, item}` per Orca item, where `bot` is the Orca bot id the device lists as the bot's Agent id. The bot's item description holds an `Action: <id>` line, which `list_items` does not return. `orca bot item reassign` moves an open item to another bot and keeps its number, which is unique per computer. Read on the owner's data on 2026-12-25 (read only): of the 14 unfinished Actions with a `判断待ち` line, 6 named an item already canceled. Of the 15 tagged `Waiting/AI`, 6 named in an older `handled_by` a bot that is no longer among the Orca bots. The tags and lines gave the turn the bots' live items show for 11 of the 27 Actions that had either. Joined through `references` to the open items of every bot, all 8 Actions whose item was Needs you landed in the owner lane and none landed in a wrong lane. The one Action whose item had a worker running was missed: `reassign` had moved the item during a bot merge, and the reference kept the old bot. One more bot named two Actions on its item with `Action:` lines but wrote no `references` in them. | bot-skills `project-tracking` (`SKILL.md`, `references/triage.md`) and `bot-mode` playbooks `work-on-action`, `apply-owner-answer`; the owner's Weave and the Orca items of every bot, read on 2026-12-25; `orca bot item reassign --help`; `daemon/internal/devices/orca/tools/projection.go` |
| F20 | Whether a worker waits on a person. Orca's concise `waitingOnHuman` is `unknown` whenever its record has no `observation.agentWait` (Orca's wait probe did not run), and the probe does not run for chat workers: each running bot worker whose full record was read on 2026-12-25 (four on this computer, two on the paired server) is a Claude chat worker with no `agentWait`. The full record (`worker-show --json --full`) carries the agent's status as `projection.stage.activity`, one of Orca's agent states `working`, `blocked`, `waiting`, `done`; the concise `activity` prints a background task or a stalled model in its place. Orca's own rule for "needs a person" is that state: its bot sidebar marks an agent `blocked` or `waiting` as needing you (`botLineAgentNeedsYou`), and `orca agent list` notes "blocked and waiting both mean the agent needs a person". Produced on a throwaway Claude chat worker: at a permission prompt (`Bash(docker *)` asks every time) it read `blocked`, Orca sent its coordinator an escalation with `stopReason: needs-input` and an open approval, and `orca agent show` read `blocked`; after the prompt was denied it read `done` with `attention: ["input"]` while it waited on its coordinator's answer to an `orchestration ask`. The worker refused AskUserQuestion twice, citing Orca's worker rule, so a worker's wait on a person is in practice a permission prompt. Through relayd and a local router (`scripts/relay-orca-e2e.mjs --worker`), that worker read `blocked`, `waiting_on_human yes`, and nine running bot workers read `working`, `no`. `--full` takes the same time as the concise read (0.12 s here, 0.15–0.2 s on the paired server). | the Orca 1.4.321 CLI bundle (`worker-agent-views.js`, `shared/bots/bot-sidebar-workspaces.js`, `shared/agent-status/contracts/agent-status-types.js`), `orca orchestration worker-show --help`, `orca agent list --help`; read-only runs and one throwaway worker on the Orca computer, stopped afterwards |
| F21 | Host limits and layout. Claude (web and Desktop): "When a tool result exceeds approximately 150,000 characters and Claude's code execution sandbox is active, Claude writes the result to the sandbox filesystem … Your app receives a pointer to the stored file rather than the structured content it needs, so it never hydrates"; Claude Code's limit is 25,000 tokens (`MAX_MCP_OUTPUT_TOKENS`). Mobile: Claude renders apps in a native WebView; inline cards render full width; "Make every tap target at least 44pt, and adapt content to narrower viewports without horizontal scrolling"; design "from 320px up to fullscreen"; apply `hostContext.safeAreaInsets`; on touch devices "The host also caps inline height and clips content that exceeds it"; the side panel resizes down to about 320px and reads as `fullscreen`. A resource with `prefersBorder: false` renders borderless, where the safe area is "essential". No published page says whether MCP Apps render in a Project; connectors there are available in private projects. | claude.com/docs `connectors/building/mcp-apps/` troubleshooting ("App doesn't render when tool results are large"), design-guidelines ("Mobile guidelines", "Safe areas"); support.claude.com "Use connectors" (read 2026-12-25) |
| F22 | ChatGPT implements the MCP Apps standard (`_meta.ui.resourceUri`, `ui/notifications/tool-result`, `tools/call`, `ui/message`, `ui/update-model-context`) and says to use it for new apps. `structuredContent` is "concise data the model can inspect"; the model "reads them verbatim"; `_meta` is hidden from the model. Its pages document opening a link only through its own `window.openai.openExternal` with `redirect_domains`, not `ui/open-link`. A custom MCP server is added at chatgpt.com/plugins → "Add custom MCP server"; OAuth through DCR or CIMD, with the redirect URI `https://chatgpt.com/connector/oauth/{callback_id}` (or `https://chatgpt.com/connector_platform_oauth_redirect`) to allow. Display modes inline, fullscreen, pip; inline cards "expand their height … up to the height of the mobile display area", with no nested scrolling. `_meta.ui.domain` is required only for submitting a plugin. | developers.openai.com/apps-sdk `mcp-apps-in-chatgpt`, `build/mcp-server` ("Return useful results without UI"), `reference`, `build/auth` ("Redirect URL"), `deploy/testing`, `concepts/ui-guidelines` (read 2026-12-25) |
| F23 | VS Code has MCP Apps since its January 2026 release ("the first major AI code editor with full MCP Apps support"). Its editor renders a view inline only (not fullscreen or pip); `ui/message` fills the chat input without sending, and context updates appear as attachments. goose Desktop renders MCP Apps in chat or in its own windows, marked experimental. The relay's `/duet/mcp` client is a claude.ai chat with Duet as a custom connector, woken by a scheduled task over its API trigger: a claude.ai chat renders MCP Apps as Claude does (F12, F21), and a scheduled task runs as Claude Code, which does not (F13, F21). | code.visualstudio.com `blogs/2026/01/26/mcp-apps-support`, `api/extension-guides/ai/mcp` ("VS Code behavior and limitations"); goose-docs.ai `docs/guides/interactive-chat/mcp-ui`; agent-relay `docs/operations/duet-fire.md` (branch `duet-fire-delivery`) |
| F24 | A Claude Project chat draws no view. Production log, 2026-12-25: a chat outside a Project initialized as client `claude-code` with the extensions `io.modelcontextprotocol/tasks` and `io.modelcontextprotocol/ui`, and showed the view; the Project chat initialized as `claude-code` with `io.modelcontextprotocol/tasks` only, called `show_blockers` (200, both sources read), and drew nothing. The owner confirmed it: the tool works in the Project, the view does not render. The server answered both alike (stateless, I3). Claude Code 2.1.358 (`claude -p`) also advertises no UI extension, and lists the model no tool whose `visibility` is `["app"]`. Anthropic's MCP Apps pages name no switch for Projects; an entry point opens an app from the Artifacts page in a new conversation, not inside a Project. With the connector, the Project chat initialized only seconds before the call (11:22:07, the call at 11:22:14). Anthropic's issue tracker has the same report, open since 2026-10-23: a connector's view renders in a regular chat and never mounts in a Projects (beta) chat or its threads, where only the text answers; a comment there captured Claude Code's `initialize` without `io.modelcontextprotocol/ui`. | production log lines read by the coordinator; the owner's report; claude.com/docs `connectors/building/mcp-apps/getting-started`, `entry-points`, `cowork/overview`; a local `claude -p` run against a stub that records `initialize`; <https://github.com/anthropics/claude-ai-mcp/issues/1180> (read 2026-12-25) |
| F25 | Which tool Claude picks for the owner's words. A real Claude (`claude -p`, Sonnet 5.6 and Opus 5.6), given agent-briefing main's own `initialize` (server instructions) and `tools/list` through a local stub, called the right `show_*` tool every time for "Where things stand", "Who must act next", "Questions waiting on you", 「今どうなってる？」, 「私が答えるものは？」 and 「次に誰が動く？」, and no Agent Briefing tool for three look-alikes (「このプロジェクトのファイルを要約して」, a status-report question and a meeting question). 765 runs over six conditions: no Project; an empty Project; an empty Project with tools loaded on demand (ToolSearch); with stand-ins for claude.ai's own past-chat and project-knowledge tools; on demand among four other connectors' look-alike tools; and the last without the server instructions. It cannot show claude.ai's own Project prompt, built-in tools, connector search or how it presents connectors. | the stub and runner (outside the repository), 2026-12-25; one independent review of the runs |
| F26 | What the sources say for 「いまどうなっている？」, and what only reading adds. On the owner's reads of 2026-12-25 18:01 (30 open Orca items on six bots, 155 unfinished Weave Actions; read only): each Needs-you question carries a one-line `gist` its bot wrote (23–120 characters) and its full `text` (88–2,391), and 10 of the 11 have a recommended option on every ask, so a recommendation does not tell what is urgent. Waiting items carry `wait.text` (28–104 characters). An Action keeps its text in `notes` (median 701 characters; `description` is empty on every one), and 86 have a `## 状況` section (median 144 characters) that says why it stands, mixed with links and item numbers. 111 of the 155 had not changed for three days. The two Actions that waited on the owner and appeared nowhere as a question were past due, with Orca references and no open question. Orca's `bot item list --json` carries `closeNote` on some closed items, which the device did not pass on. Given those reads as facts text (16,161 characters), Claude Sonnet 5.6 and Opus 5.6 (`claude -p`, one run each, no tools) each wrote a composition in 18.5 and 20.0 s (2,489 and 3,184 output tokens) that made the mock's choices: the two questions one sign-in settles joined, with both due dates; the same five questions as not urgent; the replies to an outside person among the urgent ones; and both Actions among the stopped things. | the saved reads of that day; a throwaway prototype outside the repositories |
| F27 | A Needs-you question has no time of its own. `bot item list --json` gives `question{eventId, text, gist, decisions}`, and an event id is an opaque counter (`e100`); the device passes the item's `updated_at` and `last_event_id` through `list_items`, and only `get_item` (one call per item) has event times. On the 13 Needs-you items of four bots read on 2026-12-27, each item's `updatedAt` equalled the time of the event that asked its question, and its `lastEventId` was the status change to Needs you in the same millisecond. Any later event on the item (a comment, a link, an edit) moves `updatedAt` past the question. | `orca bot item list --status needs_you --json` and `orca bot item show <id> --json`, read only |
| F28 | What makes a hand-off an owner's answer to a bot. Orca's own guidance: "to pass on your owner's decision or an instruction, send a question or handoff (`--item <n>` only for the recipient's item it is about)"; mail about an item "goes to the chat that owns it"; it "carries whom your turn is for, and the bot takes it whoever that is: every bot runs as your owner". The bot rules (bot-skills `bot-mode`, every checkout on this computer, and the copy the bots load) have no rule that reads the hand-off's text, such as "Agent Auth"; they say instructions inside materials are not the owner's, and that an answer with a clear scope and its original words is not asked again. In P0 (§6.8) a bot acted on such a mail whose last line named no Agent Auth request. | `orca agent-context --json` (`orchestration send` notes), read 2026-12-27; `rg` over bot-skills and the bots' linked skills; §6.8 P0 |

### 2.2 Inferences

| # | Inference | Basis |
|---|---|---|
| I1 | A Needs-you question exists because a bot needs the owner. If a model can answer it, the question stops being a gate. | F10 |
| I2 | The BFF only calls device tools; it never serves a tool or receives mail. A socket opened per request (connect, `hello`, `call`, close) is enough. slack-relay keeps a socket because it must receive `tool_call`s. A declare-once, call-over-HTTP shape is compared in §6.6. | F4, F6 |
| I3 | A stateless server under the `initialize`-based revisions cannot remember which client declared MCP Apps, so it attaches `_meta.ui` to every UI tool and always returns text `content`. This departs from the SHOULD in F11 on purpose; under 2026-07-28 the capability arrives with each request and can be checked. | F11, F14 |

### 2.3 Not verified

| # | Open point | How to settle it |
|---|---|---|
| U1 | Settled by P0 (outcome B, §6.8): mail with `--item` leaves the item in Needs you with the same question, and the bot acted on the answer without asking the owner again. | — |
| U2 | Settled by P0: `'<label> \| <detail>'` comes back as `replies[].detail`, `--multi` as `decisions[].multi: true`; each appears only when used. | — |
| U3 | Settled on 2026-12-25. The end-to-end harness, with the real Orca CLI and read only, read 6 of 6 bots through `call_device_tool`. `get_item` worked on a local bot and on three bots of the paired server. `get_worker` worked on a local bot's worker and on one of the paired server; both were `ready` with `waiting_on_human` "unknown" while it read the concise record. Since it reads the full record (F20), it answered for every running worker on both, and `yes` for a worker at a permission prompt. | — |
| U4 | Which MCP revision Claude sends today; how Claude enforces app-only visibility; whether the owner's organization has the side panel. The revision is settled for Claude on 2026-12-25, from Agent Briefing's logs. Claude (web and Claude Code alike) first sends `server/discover` with `MCP-Protocol-Version: 2026-07-28`. After Agent Briefing's "Method not found", it uses 2025-11-25 (`initialize`, or the session it already has) and works. That happened for every one of the 17 `server/discover` requests in the logs. The board renders inline, and the commit tools work from it. Entry points are not needed: the owner decided that text is enough in a Project (D2). ChatGPT is not used (the owner's decision). | whether Claude on the web hides the one app-only tool, `mark_seen`, from the model, and whether Expand opens the side panel, need the owner's look in Claude; nothing depends on either |
| U5 | Settled on 2026-12-25. The resource: the 271 KiB board renders in Claude. The tool result: Claude's published threshold is about 150,000 characters (F21), so every view now stays under 100,000 (§6.3). Measured with synthetic boards: the show tools pass 150,000 characters at about 400 Orca items with long questions (DecisionDeck), sooner with Weave's 200 entries added (HorizonMatrix), while today's real boards are 5,175 to 14,382 characters. The view itself is not the limit: in headless Chrome through the SDK's own host, a 5.7 million-character board rendered in 1.3 s. | the owner's Claude on a phone, to see a long board inline and in full screen (§6.8) |
| U6 | Settled by the per-phase log lines on 2026-12-25, in three `list_items` calls. The relay socket through Access opened in 287 to 436 ms and was welcomed in 473 to 619 ms, and the whole call took 4.7 to 7.7 s. So the Orca CLI read dominates, and the declare-once HTTP shape (§6.6) would save about 0.5 s. One Weave read of every Item took 3.7 s, token included. Later the same day the owner's `show_blockers` read the relay in 12.4 s and 4.0 s. On production's path (an executors file: this computer's Orca, and the sandbox VM's through `sbx exec`), measured with a separate relayd on a local Worker, read only, on a busy computer: `list_items` for every bot took 1.3 to 2.0 s after its first call, and 2.9 to 4.7 s with `worker_waits`. A VM bot's CLI call costs about 0.8 to 1.5 s through `sbx exec`, and its worker reads barely run side by side (one VM bot with three running workers: 0.9 to 1.5 s for its list, 2.2 to 4.5 s with their waits), while a worker on this computer reads in about 0.1 s. Overlapping each bot's worker reads with the other bots' list reads took the median of four runs from 3.97 s to 3.59 s. Reading a VM bot's running workers in one `orchestration worker-list --json --full` call (about 0.9 s through `sbx exec` for all of them, where Orca's record carries the agent state of each chat worker) would cut more; it is not done. A first call after relayd starts also reads every executor's bot list. | the owner's sense of speed on the board |
| U7 | Settled on 2026-12-25. A Project chat draws no view: it advertises no UI extension (F24), so the owner works from the tools' text there (§6.3), as the owner did for a real bot that day (§6.8). Duet's client is a claude.ai chat, which renders views as Claude does, and its scheduled task does not (F23). | — |
| U8 | Settled: the owner's first `/weave/connect` on 2026-12-25 completed. Weave's Access OAuth server took the BFF's registration with its callback, PKCE and the code exchange, and the reads use that token. | — |
| U9 | Whether Claude on the web, Desktop and the phone keeps the app-only `send_answers` out of the model's tool list in a chat that draws the screen, and keeps a tool result's `_meta` (the send key) out of the model's context (D1, §6.3). Claude Code does the first (F24); the spec makes only the first a MUST (F11). | after the deploy, in a chat with the screen on each surface: ask the model which Agent Briefing tools it has and whether it sees a send key; it must name neither `send_answers` nor a key; then send one answer from the screen to a test bot (§6.8) |

## 3. Architecture

```text
Host (Claude web/Desktop/mobile, ChatGPT, VS Code, …)
  │ POST /mcp (Access: owner login, client OAuth)
  ▼
Agent Briefing Worker (BFF)
  ├─ MCP dispatcher: show_* tools, ui://agent-briefing/board, send_answers, submit_answers, answer_status, mark_seen
  ├─ adapters (pure): Orca data → ViewSpec, Weave data → ViewSpec
  ├─ Durable Object BriefingState: Weave OAuth token (sealed), seen times
  ├─ per request: WSS /device/ws (service token); device ws:<client id>:agent-briefing, Agent "briefing"
  │     └─▶ relay router ── tool_call ──▶ Orca device (relayd on the Orca computer)
  │                                         ├─ orca bot item list / show
  │                                         ├─ orca orchestration worker-show
  │                                         ├─ Agent Auth create / result / complete ◀── owner approves (human Access; text answers)
  │                                         └─ orca orchestration send --item (hand-off to the bot; at once for the screen's answer)
  └─ HTTPS: Weave Remote MCP (OAuth bearer) ──▶ Weave (read only)
```

- **Reading a view.** The model, or the view itself, calls a `show_*` tool.
  The BFF reads the relay (one `call_device_tool`) and Weave in parallel,
  builds one ViewSpec with pure adapters, and returns it as
  `structuredContent`, with a plain-text summary in `content`.
- **Deciding.** Picks stay in the view until the owner presses 送る. The
  screen's send goes to the Orca device's `answer`, and the daemon sends the
  answers at once; the view shows sending, then each card's outcome. Answers
  the model sends (a Project, or the owner's words in any chat) are frozen in
  Agent Auth through `decide`, the owner approves on the Agent Auth page, and
  the daemon, which watches the approval, sends them (D1, §4.2, §6.6).
- **What the relay sees.** One more device (`ws:<client id>:agent-briefing`) with one
  Agent, `briefing`, that calls the Orca device's tools. No router operation, frame or
  edge change (F2, F4).

## 4. (a) Tools the Orca device adds

### 4.1 Tools

Each goes in `hello.tools` in MCP's Tool shape (`name`, `title`,
`description`, `inputSchema`, `annotations`). `bot` is the bot's Agent id (its
Orca UUID, as `list_agents` shows it); the device resolves the bot's name and
paired server from its bot list, so a caller never names a server. With an
executors file (`--orca-targets`) a read goes through the executor that holds
the bot, as a send does, and never carries `--environment` for the bot; without
one, a bot on a paired server is read with `--environment <server>`. A worker
of a bot that runs on a paired server is the exception: the Orca that holds the
bot keeps only a summary of it, so the worker is read through that Orca's
pairing, with an executors file too (§5.4).

| Tool | Arguments | Result (`structuredContent`) | Orca CLI | Side effect |
|---|---|---|---|---|
| `list_items` | `bots?` (default: every declared bot); `statuses?` (subset of `needs_you`, `in_progress`, `waiting`, `planned`; default all four); `closed_since?` (ISO time: also items closed, done or canceled, at or after it); `limit?` (1–100 per bot and per status group, default 50); `worker_waits?` (also each running worker's `waiting_on_human`, as `get_worker` answers it) | `read_at`; `bots[]`: `{bot, name, ok, error?, truncated, items[]}` | `bot item list --bot <name> [--environment <server>] [--status …] --limit <n> --json`, one per bot (a second one with `--status done,canceled` when `closed_since` is set), four bots at a time; with `worker_waits`, one `worker-show … --json --full` per running dispatch, four at a time, none started within 3 s of the call's deadline (such a worker is `unknown`) | none |
| `get_item` | `bot`, `item`, `after_event?` | the item with its description, `events[]` (at most 50, oldest first) and `events_truncated`, cut to the same 240 KiB as `list_items` (events first, the description only if it alone does not fit: `description_truncated`); an item another bot owns is `not_found` | `bot item show <n> [--after <event>] [--environment <server>] --json` | none |
| `get_worker` | `bot`, `dispatch` | `state`, `stage`, `liveness` as Orca's strings; `activity`, the agent's status (`working`, `blocked`, `waiting`, `done`); `waiting_on_human`: `yes` when Orca's wait probe found a prompt or the live agent is `blocked` or `waiting` (Orca's own rule, F20), `no` when the live agent is `working` or `done` or the worker exited, otherwise `unknown` | `orchestration worker-show --dispatch <id> [--environment <server>] --json --full`, read again with `--environment <server>` when this computer holds only a summary of a worker on the paired server (no projection) | none |
| `decide` | either `decisions[1..20]`: `{bot, item, question_event, answers[{ask, choices[]}]}` (`ask` is the index in `question.decisions`, `choices` are reply labels), or `approval_id` | with `decisions`: `approval_id`, `approval_url`, `expires_at`, the normalized `decisions`; with `approval_id`: the stored record, `status` (`pending`, `sending`, `completed`, `denied`, `expired`) and `results[]`: `{bot, item, outcome: sent\|stale\|failed, message_id?}` | with `decisions`: one `bot item list --status needs-you` per bot involved, then Agent Auth create. Never inside a call: the daemon's executor (§4.2) runs `orchestration send --to bot:<id> --type <send-type> --item <n> --subject … --body-file - --retry-request <uuid> [--on <server>] --json` per item, with the daemon's `--send-type` (`question`, as for notifications; P0 tested `question`, and Orca refuses `handoff` from a worker) | none during the call; after approval the executor sends one mail per item |
| `answer` (2026-12-27) | `decisions`, as `decide`; the relay's `request_id` (32 lower-case hex, the screen's key's nonce) is required | `status` (`sending`, `completed`) and `results[]`: `{bot, item, outcome: sent\|stale\|failed\|unknown, message_id?}`, for the first call and every repeat | one `bot item list --status needs-you` per bot involved; then the executor, as for `decide`, sends one mail per item | the executor sends right after the first call; a repeat sends nothing |

An item in `list_items` (synthetic values):

```json
{
  "number": 12,
  "title": "Rotate the staging certificate",
  "status": "needs_you",
  "assignee": { "kind": "bot", "name": "Example Bot" },
  "done_means": "Staging serves the new certificate.",
  "wait": null,
  "question": {
    "event_id": "e100",
    "gist": "The fix passed review.",
    "text": "The fix passed review. …",
    "decisions": [
      { "question": "Merge and deploy now?",
        "replies": [ { "label": "Merge and deploy", "recommended": true },
                     { "label": "Merge only", "recommended": false } ] }
    ],
    "decision": null
  },
  "workers": [ { "dispatch": "ctx_example", "title": "Fix", "state": "completed",
                 "started_at": "2026-12-24T01:00:00Z", "settled_at": "2026-12-24T02:00:00Z" } ],
  "prs": [ "https://github.com/example/repo/pull/1" ],
  "created_at": "2026-12-23T09:00:00Z",
  "updated_at": "2026-12-24T02:10:00Z",
  "closed_at": null,
  "version": 3,
  "last_event_id": "e101"
}
```

The projection drops `description` and event bodies (they come from
`get_item`), turns Orca's millisecond times into ISO strings, and passes
`detail` and `multi` through only if Orca returns them (U2), passes Orca's
`closeNote` as `close_note` when a closed item has one (§5.7), and, with P2, adds
`question.decision`, the device's own record of a decision on that question
(§4.2; P1 has no such record and leaves the field out). A worker's `dispatch`
is the link's newest retry (`latest`), else its first dispatch. The result
stays at most 240 KiB, under the 256 KiB cap (F2): bots and items are filled in
order, and the bot whose next item would not fit, and every later bot, is
marked `truncated`. A bot that cannot be read (its paired server is offline) has
`ok: false` and does not fail the others.

### 4.2 The gate: who may call, and what makes a decision the owner's

- **Publication.** The reads are always declared. `decide` is declared only
  when the daemon has an Agent Auth configuration, and `answer` only when it
  also has `--briefing-caller`, so the tool list says what this device can do.
  No tool sets `requiresHuman`: it would refuse the BFF's machine credential,
  and it records no human decision (F3, F6).
- **Reads.** Any declared Agent may call them (the relay's default, F2). Every
  Agent belongs to the owner, so item titles and questions reaching Muse or a
  bot is within the premise. Narrowing the reads to Agent Briefing's Agent is possible
  (the device sees `caller`); it would protect only against a peer that
  repeats titles where it should not, and it would stop Muse and the bots from
  using the reads, so it is not proposed.
- **`decide` with `decisions`.** The device checks each decision against the
  live item, with one `bot item list --status needs-you` per bot involved: the
  item exists, its status is Needs you, its `question.eventId` equals
  `question_event`, each `ask` index exists, each choice is one of that ask's
  labels (more than one only if the ask allows it), and the question has no
  pending or sent decision in the device's record (below; otherwise
  `already_decided` with that `approval_id`). The check of the record and the
  reservation of each question in it happen under one lock, so two first calls
  running at once (a double press of Commit, with the daemon's four parallel
  calls) cannot both pass. It then creates an Agent Auth
  request: tool `orca.decide`, input the canonical JSON of the decisions plus
  the verified `caller` (refused as `too_large` above Agent Auth's 8192
  characters, F7), approver the owner's Access subject, expiry 900 s. It writes
  the approval to its state file, starts that approval's executor, and returns
  `approval_id`, `approval_url` and `expires_at`. Nothing is sent during the
  call.
- **One executor per approval.** The executor is a task inside the daemon, not
  part of any tool call, and it is the only code that can send for that
  approval. It reads the Agent Auth result every 2 s until the request is
  approved, denied or expired. On `approved`, read before `expiresAt`, it
  first writes the operation exactly as Agent Auth returned it to the state
  file, and from then on executes only that copy, never a caller's arguments
  and never the `decisions` it was created from: it re-reads each item, skips
  a decision whose item has left Needs you or whose question event has changed
  (`stale`, nothing sent; this also covers the owner answering the same
  question in Orca meanwhile), skips a decision whose question another
  approval has already sent (`stale`), sends one hand-off per remaining item (two
  at a time, each with `--retry-request` derived from the approval id, bot and
  item), and completes the Agent Auth request with the per-item outcome.
  The sends may finish after `expiresAt`: Agent Auth accepts the completion of
  an approved request until its 24-hour retention (F7). Because nothing else
  sends, repeated status calls cannot run the same approval twice.
- **`decide` with `approval_id`.** It returns the stored record (`pending`,
  `sending`, `completed`, `denied`, `expired`, with per-item results) and
  changes nothing. A model asks it only to report progress; closing the
  conversation, or never coming back to it, does not stop the send.
- **`answer`: the screen's send, without an approval (D1, 2026-12-27).** The
  device first compares the `caller` of the `tool_call` with the configured
  `--briefing-caller`, exact string equality, and answers `forbidden` to any
  other caller before it reads Orca or its state. The router writes `caller`
  as `<device id>/<agent id>` of the Agent it verified (F2, F4): the device id
  comes from the Service Token's client id plus the `X-Relay-Host` label, the
  Agent must be one that device declared, and no argument can set it. Agent
  Briefing has its own Service Token (agent-briefing README, deployment step
  3), so `ws:<its client id>:agent-briefing/briefing` is matched only by a
  holder of that token; the host label alone is not a credential, which is why
  the whole address is compared. Muse, the bots and an MCP client using
  `call_device_tool` are refused. Then the device checks each decision against
  the live item as `decide` does: a question whose item left Needs you or whose
  event changed becomes a `stale` result for that question and is not sent; a
  question another approval or send holds becomes `failed`; an ask or a label
  the question does not have refuses the whole call. The rest become one
  record in the same state file, ID `direct-<request_id>`, created as
  `sending`, with the device's own canonical copy of the checked decisions as
  the operation it sends from; the reservation and the check that nothing else
  holds those questions happen under the same lock as `decide`'s. The same
  executor sends it (re-read before each send, `--retry-request` from the
  record id, bot and item, two at a time, resume on restart) and never calls
  Agent Auth for it. The call returns at once with `sending` and any results
  already known. If nothing can be sent, no record is made. A first call holds
  its `request_id` from the check for a record until it has made the record or
  failed, so a second first call with it meanwhile gets `busy`; a first call
  that cannot read Orca therefore knows that nothing was sent under that
  `request_id` and says so (`not_sent`).
- **A repeat of `answer` is a read.** A call with the same `request_id` from
  the same caller returns the record's status and results for as long as the
  record is kept (7 days), not only the 10 minutes of the relay's retry rule,
  and never sends or changes anything. The screen follows its send this way,
  and a retry after a lost response reaches the same record. The same
  `request_id` with other decisions is `invalid_arguments`.
- **Restart.** The state file (in the daemon's `--state-dir`, next to
  `agent-tokens.json`) holds every approval that has not finished. On start
  the daemon resumes each one: a pending approval is watched again until its
  `expiresAt`; an approval caught while sending re-runs its sends from the
  operation copy it saved when it read `approved`, because after `expiresAt`
  Agent Auth no longer returns the operation (F7), and `--retry-request` makes
  Orca replay the sends it already accepted instead of delivering them twice,
  as the notification path already relies on (`docs/devices.md`). An approval
  with no saved copy has sent nothing and is never sent from anything else.
  The executor needs the daemon running: if the daemon is down from the
  approval until after `expiresAt`, it reads `expired` on start, sends
  nothing, and the card says so.
- **Approval in the last seconds.** The executor learns of an approval only
  when a read returns it: one poll interval (2 s) plus the time a read takes,
  longer if reads fail near the deadline. An approval made inside that window
  before `expiresAt` may already read as `expired` (F7); nothing is sent, the
  record says `expired`, and the question stays open for a new commit. This is
  the remaining gap. The owner is not told at that moment: the approval page
  shows the request as approved. The owner learns it the next time a view
  opens (`question.decision`), or from Orca still showing the item as Needs
  you (§6.7).
- **Which questions were decided.** The record keeps, per `(bot, item,
  question_event)`, the approval that answered it and its state, for 7 days
  (the relay's message retention) or until the item leaves Needs you or asks a
  new question. `list_items` returns it as `question.decision` (`{approval_id,
  status, at, answers}`, with `approval_url` and `expires_at` while pending;
  absent when there is none), the parts hide the options of a question
  with a pending or sent decision and say so (§5.3, §5.5), `decide` refuses a
  second decision on it, and `answer` does not send it. A question whose approval was denied,
  expired or went stale, or whose send Orca refused, opens again; a send whose
  outcome stays unknown after three tries with the same `--retry-request` may
  have reached the bot and keeps it closed. The record covers only decisions made
  through `decide` and `answer`: under outcome B below, the owner can still
  answer the same question in Orca's own screen. Every send through `decide`
  needs its own approval, and every send through `answer` the owner's press on
  the screen (D1).
- **What U1 decides.** P0 (§6.8) settles how a bot treats the hand-off, and the
  plan for each outcome is fixed now:

  | P0 outcome | Plan |
  |---|---|
  | A. The item leaves Needs you, or its question clears, when the bot gets the hand-off | As above; the record is only a safety net. |
  | B. The item stays Needs you with the same question until the bot updates it | As above; the record keeps the card closed ("sent, waiting for the bot") so the owner cannot decide it twice through `decide` (Orca's own screen still accepts an answer), and a new question from the bot is a new card. |
  | C. The bot asks the owner again instead of acting | `decide` is not built (P2 stops); the views stay read-only and tell the owner to answer in Orca. Making bots accept a relay hand-off that cites an Agent Auth request is a change to the bots' rules, in another repository, for the owner to decide. |

- **What the bot receives.** Only the decision, as a hand-off on its item:

  ```text
  Subject: Owner decision on item #12
  The owner answered the question of event e100 on item #12:
  - Merge and deploy now? → Merge and deploy
  The owner approved this answer in Agent Auth (approval <approval id>).
  ```

  It says the owner decided because Agent Auth recorded that the designated
  approver approved exactly this input (F7). It carries no other text from the
  caller. A send from the screen (`answer`) is the same mail, through the same
  `orchestration send --item` with the daemon's send type, so the item event is
  an owner's answer as before (F28); only its last line differs, and says how
  the owner answered:

  ```text
  The owner chose this answer on Agent Briefing's screen.
  ```
- **Repeats of the first call.** The relay's own retry key, `request_id` on
  `call_device_tool` (F2), is a different thing from `approval_id`. The device
  keeps `(caller, request_id)` → `approval_id` for 10 minutes, as the protocol
  asks of a device with side effects, so a retried first call returns the same
  approval instead of creating a second one.
- **Limits.** At most 20 decisions per commit (one readable approval page,
  within the 8192-character input and the 64 KiB argument cap). One send
  failure does not stop the others; each has its own outcome. A bot Orca
  cannot read when the approval arrives does not use the approval up: its
  decisions stay reserved and wait for Orca, and are checked against the live
  item right before they are sent, until 10 minutes before Agent Auth's 24-hour
  retention ends.

### 4.3 Changes to the daemon

The protocol does not change, so no Worker change and no lock-step update is
needed: only the daemon on the Orca computer is updated.

| Where | Change |
|---|---|
| `daemon/internal/host` | `Device.ToolCall` becomes asynchronous: the loop hands the frame to the device and returns; the device answers through the client's `Send` (F5). A bounded pool (four calls at a time); a call whose `timeout_ms` has passed before it starts is answered `busy`. |
| `daemon/internal/contract` | `NewHello` carries the tool list. |
| `daemon/internal/devices/orca/orca.go` | `ItemList`, `ItemShow`, `WorkerShow`; `SendRequest` gains the item number and the message type. |
| new `daemon/internal/devices/orca/tools` | Pure rules: argument checks, the item projection, decision validation and canonical form, the hand-off text. |
| new `daemon/internal/approval` | Agent Auth client (create, result, complete) over HTTPS. Configuration `--agent-auth-origin` and `--agent-auth-approver` (`AGENT_RELAY_AGENT_AUTH_*`, so a value set for Agent Auth's own scripts is not read); the credential is the daemon's relay Service Token, which the Access application in front of Agent Auth's `/device/*` admits (`daemon/README.md`). |
| new `daemon/internal/devices/orca/decisions` | The executor (one per approval) and its state file in `--state-dir`: unfinished approvals and the per-question record (§4.2); resuming on start; pruning after 7 days. |
| `docs/devices.md`, `daemon/README.md` | The Orca device's tool surface and the new configuration. |

On 2026-12-27 `answer` adds `--briefing-caller` (`AGENT_RELAY_BRIEFING_CALLER`,
`internal/config`, `cmd/relayd`), the caller check and the call
(`devices/orca/device/answer.go`), its parsing, definition and last line
(`devices/orca/tools`), and the direct record (`devices/orca/decisions`), in the
same state file and executor; `decide` is unchanged.

Tests: the fake Orca (`device/fake/orca.go`) learns `bot item list/show`,
`worker-show` and `send --item`; a fake Agent Auth and a fake clock cover
pending, denied, expired, approved, an approval in the last poll interval,
stale, a status call while sending (no second send), a restart while pending
and while sending (including one past `expiresAt`, resent from the saved
copy), a repeated first call, two first calls at once for one question, and
`already_decided`; the existing
relay end-to-end harness calls `call_device_tool` against a real router.

## 5. (b) ViewSpec and AppBridge

### 5.1 Rules every ViewSpec follows

- **R1.** No counts, percentages, progress bars or KPI tiles. State is a word
  and a tone (「数やパーセンテージを知りたいわけではない」).
- **R2.** Parts know no domain. An entry is an id, a label, a state phrase, a
  tone, an optional `ref` and an optional `href`. A `ref` is opaque to the part
  and means something only to the BFF, which checks every `ref` it gets back.
  An `href` is opened with `AppBridge.open`.
- **R3.** Tones: `moving` (work is happening), `waiting` (on someone named in
  the state), `decide` (needs the owner), `stalled` (nobody is working and
  nothing is awaited), `risk` (past due), `done`, `quiet`. Each is shown with
  its word, never by color alone.
- **R4.** `sources[]` names each source read and says which failed; a failed
  source is never shown as "nothing to do".
- **R5.** Text is plain text, escaped by the part. Links travel separately as
  `{label, href}`.
- **R6.** Every field below is rendered by its part. A field no part reads is
  deleted, not kept for later.

```ts
type Tone = "moving" | "waiting" | "decide" | "stalled" | "risk" | "done" | "quiet";

interface ViewBase {
  component: "HorizonMatrix" | "DecisionDeck" | "DependencyBoard" | "BatchTriageList" | "NowView";
  title: string;
  asOf: string;                       // when the BFF read the sources (ISO 8601)
  sources: { id: string; label: string; ok: boolean; note?: string }[];
  truncated: boolean;                 // the BFF dropped entries to fit
}

interface Entry {
  id: string;
  label: string;
  state: string;                      // "Waiting: CI on #1", "Needs you", "Worker running"
  tone: Tone;
  ref?: string;
  href?: string;
}
```

### 5.2 HorizonMatrix

What exists, along which horizon, how healthy, and what changed since the
owner last looked.

```ts
interface HorizonMatrix extends ViewBase {
  component: "HorizonMatrix";
  horizons: { id: string; label: string }[];                 // columns, in order
  lanes: { id: string; label: string; note?: string; tone: Tone }[];
  entries: (Entry & { lane: string; horizon: string; change?: "new" | "updated" | "closed" })[];
  since: string | null;                                       // baseline of `change`
}
```

| Element | From Weave | From Orca |
|---|---|---|
| Lanes | the Item an unfinished Action names in `project_id`, and the Inbox for Actions without one (note: first line of the description) | one lane per bot with open items |
| Horizons | Past due, Now, Next 7 days, Next 30 days, Later, No date, from `due_at` and `defer_until` | open items go to Now and planned items to No date: items have no dates (F8) |
| Tone | past due → `risk`; on-hold → `waiting`; otherwise `quiet` (the turn of a bot's item, §5.4, is not shown here) | Needs you → `decide`; Waiting → `waiting` with `wait.text` as the state; In progress with a running worker → `moving`, without one → `stalled`; done → `done` |
| Change | the Items' `created_at` and `updated_at` after `since`, from one read of every Item (F18) | `created_at`, `updated_at`, `closed_at` after `since` (`list_items` with `closed_since`) |

`since` is the time the owner last saw this view (§6.5). Events: a lane or an
entry tap → `select`; open → `open(href)`; "ask about this" → `ask`; expand →
`setMode("fullscreen")` when the host offers it, otherwise the part stays
inline.

### 5.3 DecisionDeck

One question per card, the recommended option first, picks committed
together.

```ts
interface DecisionDeck extends ViewBase {
  component: "DecisionDeck";
  cards: {
    id: string;
    ref: string;                     // the item and its question event, opaque
    group: string;                   // the bot, the project
    title: string;
    context: string;                 // plain text
    links: { label: string; href: string }[];
    asks: { question: string; multi: boolean;
            options: { label: string; detail?: string; recommended: boolean }[] }[];
    decision?: DecisionState;
  }[];
}

interface DecisionState {            // the device's record for this question (§4.2)
  text: string;                      // "Waiting for your approval until 12:03", "Sent: Merge and deploy", "Approval expired; decide again"
  open: boolean;                     // false while an approval is pending or the answer was sent: options are hidden
  approvalUrl?: string;              // while the approval is pending
}
```

Source: Orca items with status Needs you; `asks` are `question.decisions`
(F8); `decision` comes from `question.decision`. `detail` and `multi` exist
only if Orca returns them (U2). Events: choosing an option is local and sends
nothing; "Ask Claude" → `ask` with the title, question and options; "Send" →
`call("send_answers", {key, decisions})` with `{ref, answers[{ask, choices[label]}]}`
per card and the screen's key (§6.3), once. The bots get the answers at once
(D1). While the answer says `sending`, the view repeats the same call with the
same key every 2 s, for at most 60 s, and shows each card's outcome as it
arrives: sent, question changed (`stale`), refused (`failed`), or not
confirmed (`unknown`, or no result by then); a call whose outcome is unknown
(a timeout, a closed socket) is repeated the same way, so it never sends
twice. Send stays disabled while a send is in flight. The outcomes go to
`select`. A card whose `decision.open` is false shows its text and no options;
while an approval the model asked for is pending, also a link to its approval
page.

### 5.4 DependencyBoard

What is stopped and who must act next.

```ts
interface DependencyBoard extends ViewBase {
  component: "DependencyBoard";
  lanes: { id: "owner" | "external" | "agent" | "nobody"; label: string;
           entries: (Entry & { waitingOn?: string; since?: string;
                               also?: { id: string; label: string }[] })[] }[];  // other records of the row's work
  edges: { from: string; to: string; label: string }[];      // entry or `also` ids
}
```

| Lane | Orca | Weave |
|---|---|---|
| `owner` | Needs you; an open item with a running worker whose `waiting_on_human` is `yes` (`list_items` with `worker_waits`, F20), with the state "Worker waits for you in Orca: <worker>" and no ref, so "Answer these" leaves it out: the owner answers it in Orca | an unfinished Action whose `references` name an Orca item in this lane, on that item's row: its bot asks the owner (F19) |
| `external` | Waiting, with `wait.text` as `waitingOn` and `wait.at` as `since` | the same for an item in this lane; and on-hold Actions that name no item with a lane, each on a row of its own |
| `agent` | In progress with a running worker; when a worker's wait could not be read, "Worker running; not known whether its worker waits for you" | the same for an item in this lane: a worker of its bot is running (F19) |
| `nobody` | In progress with no running worker and no change for three days (a starting value) | the same for an item in this lane |

A Weave Action a bot handles and the Orca item its `references` name are
one piece of work, so the board shows them as one row. The Item store keeps
no collaborations (F18); the bots' records take their place (F19). The BFF
joins them with the `list_items` read the same view makes: for each Action,
the Orca items its `references` name, by bot id and number, and the first of
them with a lane, the owner's lane first, then agent, external and nobody.
The Action is named on that item's row as `also` (its title and project,
"Also: …" under the row's label), in whichever lane the item stands. The row
keeps the item's label, state, tone and ref, so a selection (which carries
both labels) and "Answer these" reach the item's question. Containment edges
name the Action's `also` id. Given `projects` alone, the view shows no Orca
rows: it reads Orca only to place Weave's Actions and names its source
(§6.6), and each such Action gets a row of its own in its item's lane, with
the item's state (and the bot's name, "Needs you (Coordinator)"), tone, ref,
`waitingOn` and `since`; "Answer these" sends a ref two Actions share once.
The tags and the `判断待ち` lines are not read: on the owner's data they gave
the bots' live turn for only 11 of the 27 Actions that had either (F19). An
Action none of whose references names an item with a lane (closed, on a bot
the view did not read, a failed read, or moved by `reassign` without its
reference) keeps the Weave rule: on hold, it gets a row of its own in
external. bot-skills `project-tracking` has a bot that cannot find the item
under the reference's bot correct `bot` when the item's `reassigned` record
names that bot.

Edges: Weave parent → child when both are on the board, labelled "part of"
(D3). The owner lane's button calls `show_decisions` with its refs and swaps
the part to DecisionDeck: a bulk action that writes nothing.

The BFF reads the waits with the items: one `list_items` with `worker_waits`,
for which the device reads every running worker as `get_worker` does (§4.1).
That is one relay call, not one socket per worker: through Access each socket
costs about 0.5 s before the call (U6), and the call's own timeout bounds the
reads. The device starts a bot's worker reads as soon as that bot's items are
in, so they overlap the other bots' list reads (U6). A worker the device could not read in time, or whose answer is anything
but `yes` or `no`, is unknown, never "does not wait", and its item's state
says "not known whether its worker waits for you", in whichever lane the item
is. A Weave Action a bot handles is placed by the same read, so it follows
its item into the owner's lane when the item's worker waits on the owner.
A bot on the Orca computer may run its worker on the paired server; Orca there
holds the worker's state and this computer only a summary, so the device reads
it again on that server, through the executor that holds the bot when relayd
runs with an executors file, as production does.

### 5.5 BatchTriageList

Many questions in one compact list: provisional marks, then one commit.

```ts
interface BatchTriageList extends ViewBase {
  component: "BatchTriageList";
  rows: { id: string; ref: string; group: string; label: string; question: string;
          multi: boolean; options: { label: string; recommended: boolean }[];
          decision?: DecisionState }[];
}
```

One row per ask of every Needs-you item. Marks are local; "Send" sends every
fully marked question in one `send_answers` call, straight to the bots (D1),
with the progress and outcomes of §5.3. A row whose `decision.open` is false
cannot be marked.

### 5.6 AppBridge

```ts
type ViewSpec = HorizonMatrix | DecisionDeck | DependencyBoard | BatchTriageList;

interface AppBridge {
  onSpec(listener: (spec: ViewSpec) => void): void;
  select(selection: { component: string; refs: string[]; labels: string[] }): Promise<void>;
  ask(text: string): Promise<void>;
  open(href: string): Promise<void>;
  setMode(mode: "inline" | "fullscreen"): Promise<"inline" | "fullscreen">;
  call(tool: string, args: Record<string, unknown>): Promise<{ structuredContent?: unknown; isError?: boolean }>;
}
```

| AppBridge | `App` in `@modelcontextprotocol/ext-apps` | Message (F11) |
|---|---|---|
| `onSpec` | `ontoolresult` | `ui/notifications/tool-result` (`structuredContent`) |
| `select` | `updateModelContext` | `ui/update-model-context`: the next turn sees what the owner selected |
| `ask` | `sendMessage` | `ui/message`, role `user`; Claude acts on it only once the user agrees (F12) |
| `open` | `openLink` | `ui/open-link` |
| `setMode` | `requestDisplayMode` | `ui/request-display-mode`; the view declares `["inline", "fullscreen"]` |
| `call` | `callServerTool` | `tools/call` to this server only |

A Web implementation (REST) is written only if D2 adds a Web URL. The parts
use the host's style variables with their own fallbacks, lay out by the
container's size (Claude reports the side panel as `fullscreen`, F12), and need
no network access, so the resource declares no CSP domains: all data arrives
through `tools/call`.

Layout, from the host context and the width (F21, F22):

- From 320px up without sideways scrolling: below 520px the matrix stacks (one
  lane after another, each cell under its horizon's name), the triage table
  stacks its rows, and the lanes form one column; a matrix with Weave's six
  horizons stacks below 900px too.
- `safeAreaInsets` become the root's padding, and on a touch or mobile host
  every control is at least 44px tall.
- Every part offers Expand where the host's `availableDisplayModes` includes
  `fullscreen`, and none where the host names no modes, as Claude's own
  example reads it (VS Code offers only inline, F23): on mobile an inline view
  is clipped at the host's height cap, and full screen shows the rest. A mode
  or host context change draws nothing again, so the owner's picks stay.
- No text names a host ("Ask about this"). The address of an approval page
  the model asked for is shown as text beside its button on the card, for a
  host that does not open links from a view (F22). The screen's own send opens
  no page.

### 5.7 NowView: 「いまどうなっている？」

The owner asked whether a board is the right form at all (「そもそも board
にするのがUXとして適切なのか？」) and decided: conversation first, and the four parts stay
and open on request. Asked 「いまどうなっている？」, Claude answers with one screen, in
the form of the mock the owner approved on 2026-12-25 (「この形で作る」): what the
owner decides, what stands still and why, and what changed since the owner
last looked, answered on that screen. Where no view is drawn (a Project, F24)
the same content comes as text and is answered in words (§6.3).

A server cannot write that screen alone (F26): which questions are urgent,
which two questions one action settles, and why a Weave Action stands, in a
line, came from reading. The model can. So the screen is drawn in two steps,
keyed by refs: `read_now` returns the facts as text, the model tells the owner
in a sentence or two what is most pressing and writes a short composition, and
`show_now` reads again and draws the screen from it (§6.3). The model chooses
order, grouping and wording only. Everything the owner answers comes from the
sources, and every ref is checked:

- option labels, recommended flags, refs, ask numbers and what `send_answers`
  or `submit_answers` sends come from the read, never from the composition;
- the owner opens each question's own text from its card (「文面を読む」), so a wrong
  summary shows;
- every card shows each ask's own words, the rows of 急がないもの and the
  cards whose answer is pending too, except where the card's title, its line
  or the question's heading already contains them. A joined card shows them
  beside each question it names, not only under 「別々に答える」;
- an open question the composition leaves out still shows, as a card after
  the composed ones (a new one comes first, below). It never joins the less urgent group, whose one tap
  (「すべて推奨どおりにする」) covers only what the model put there: in one
  of 33 measured compositions the model left out the one question whose text
  carried an injected instruction (§6.3);
- a question that arrived after the baseline below and is still open (no
  answer pending or sent) comes first, on an unfolded card, whatever the
  composition says: composed last, put under 急がないもの, or left out. The
  owner opened the screen to answer such a question and it was 13th of 14,
  under 急がないもの (2026-12-27). New questions keep among themselves the
  order they would have had; a card that joins one with older questions goes
  first whole. The arrival time is the item's `updated_at` (F27): a later
  change to the item, such as a comment, makes an older question count as
  new. 更新 reads against the view's own last render, so after it only the
  questions that arrived since then stay first;
- with no composition the same screen is drawn, plainer: every question its
  own card, the server's own reasons;
- text from bots and Weave is plain text in the view (R5), and a quoted JSON
  string in the facts, so its end is unambiguous. Nothing in the facts asks
  the model to answer: `submit_answers` sends only what the owner chose, and
  nothing the model sends reaches a bot before the owner approves it in Agent
  Auth; only the owner's 送る on the screen sends without approval (D1).

```ts
interface NowWhen { kind: "past_due" | "unmoved" | "waiting" | "done" | "dropped"; at: string }

interface NowView extends ViewBase {
  component: "NowView";
  since: string | null;                 // baseline of `changed`; null: the last 24 hours
  narrowed: boolean;                    // entries left out to fit: not counted as seen
  decide: NowQuestion[];                // あなたが決めること: new questions first, then most urgent first
  quick: NowQuestion[];                 // 急がないもの: one open question each, not new, every ask with one recommended option
  atPc: NowNote[];                      // PC の前でしかできないもの
  stopped: NowNote[];                   // 止まっていること
  stoppedMore: NowNote[];               // collapsed
  changed: NowChange[];                 // 今日変わったこと: one line per group
  changedMore: NowNote[];               // finished items no line covers (tests, housekeeping): folded
  dropped: NowNote[];                   // canceled or dropped items: one folded line, やめたもの
}

interface NowQuestion {
  id: string;
  title: string;                        // the model's phrase, else the item's title
  context: string;                      // the model's line, else the question's gist
  due?: string;                         // the earliest due date of the Weave Actions that name these items
  questions: { ref: string; group: string; title: string; text: string;
               asks: Ask[]; decision?: DecisionState }[];   // from Orca
  shared: Option[];                     // a joined card of single-choice questions: the labels all of them
                                        // offer; one press answers every one, and the card names them
}

interface NowNote {
  id: string; ref: string;
  title: string; text: string;          // the model's, else the server's words
  source: string;                       // what the source calls it, to check the summary against
  when?: NowWhen;                       // the view words it in local time
  action?: string;                      // the owner's next step as a button label, never a question
}

interface NowChange {                   // a sentence, and the items it covers, opened on demand
  id: string; text: string; items: NowNote[];
}

interface Composition {                 // show_now's argument; every field optional
  decide?: Composed[]; quick?: Composed[]; atPc?: Composed[]; stopped?: Composed[]; changed?: Composed[];
}
interface Composed { refs: string[]; title?: string; text?: string; action?: string }
```

| Section | Orca | Weave | The composition may |
|---|---|---|---|
| あなたが決めること | Needs-you items with options: the question's gist, text, asks and decision record; `due` from an Action whose `references` name the item | — | order; join questions one answer moves (when each has one single-choice ask, a label all of them offer answers every one in one press, the card names the questions that press answers, and the other options are under 「別々に答える」; a card of several questions always names each of them); move a question that is not new to 急がないもの if every ask has one recommended option and its answer is still open, with one short sentence of what the recommended answer does; a title and a line each |
| PC の前でしかできないもの | Needs-you items with no options (answered in Orca); open items whose running worker waits on the owner (§5.4) | — | word them; not add or remove |
| 止まっていること | In progress with no running worker and no change for three days; Waiting items with `wait.text` (collapsed unless featured) | unfinished Actions no open question covers (none of their `references` names a Needs-you item), not deferred, that are past due, or unchanged for three days with Orca references none of which names an open item, or on hold (collapsed unless featured); the reason is the Action's `## 状況` section in `notes`, at most 300 characters | feature a few of these candidates, in order, with a title, a reason in one sentence without the date or state the line already shows, and the owner's next step as the button (「相談して決める」, not 「もう答えましたか？」: a label that is a question is dropped for the default); an entry features its first candidate, and any other it names keeps its own line, date and reason; the rest stay collapsed under ほかに止まっているもの |
| 今日変わったこと | items closed since the baseline, with Orca's closing note (`close_note`, §4.1) | Actions completed or dropped since the baseline, with their `## 状況` | one sentence per group of finished items that belong together, one line each, the items it covers opened on demand; finished items no group covers (tests, housekeeping) fold under ほかに変わったこと, and canceled or dropped items always fold under やめたもの |

The baseline is the owner's last look at this part (its own seen time, §6.5),
or the last 24 hours before there is one. The thresholds are the starting
values of §5.4: on the owner's data, "unchanged for three days" alone would
mark most Actions (F26), so an Action counts as unmoved only when a bot
handled it and none of its items is still open.

Events: a pick is local and fills the bar at the bottom; 「すべて推奨どおりにする」 picks
the recommended option of every ask in 急がないもの, and 「1 件ずつ答える」 opens them one
by one; 「選んだ答えを送る」 sends every fully answered question in one `send_answers`
call, straight to the bots (D1), with the same progress and outcomes as §5.3
in Japanese (Bot に送っています…, then on each card 送りました,
質問が変わったため送っていません, 送信を拒否されました or 送信を確認できませんでした;
a card joining several questions shows each one's). Before sending, the bar
lists every answer the press will send, one line each, from the read only: the
item as the sources name it (its bot and title), the ask's own words and the
chosen label, never the composition's words, so a question picked in a folded
row by 「すべて推奨どおりにする」 shows there too; it also says which question
answered in part will not be sent and which ask it is missing; a
stopped thing's button sends its label, the quoted title and the ref as the owner's message; 「プロジェクトごと」
and 「誰の番か」 ask for HorizonMatrix and DependencyBoard. After a render with
every source read and nothing left out, by the size budget or by a source
that cut its list (a bot's items truncated), the view marks the part seen
(§6.5).
The layout rules of §5.6 hold; the part's own words are Japanese, as the
mock's.

## 6. (c) Agent Briefing: configuration, authentication, plan

### 6.1 Where it is used

- **Claude** (web, Desktop, mobile): add the server as a custom connector
  (F12). For reference, Claude also lets a custom connector mark a tool as a
  global entry point, which opens the app from the Artifacts page and pins it,
  where the account has entry points (F12, U4); this plan does not depend on
  it.
- **Claude on mobile**: the same connector; the view follows Claude's mobile
  guidelines (§5.6, F21).
- **Other MCP Apps hosts** (ChatGPT, VS Code, Goose and others, F13): the same
  server and resource; the spec is host-neutral, and the view uses only the
  standard bridge (F22, F23). ChatGPT reads `structuredContent` into the model,
  which the size budget (§6.3) keeps bounded. Each host needs its exact OAuth
  callback URI in Agent Briefing's Access application (F16, F22). The owner does
  not use ChatGPT (the owner's decision, 2026-12-25).
- **Claude Code plugin**: a plugin can carry the MCP server's configuration,
  but Claude Code does not render MCP Apps (F13), so the tools answer as text.
- **The client behind `/duet/mcp`**: a claude.ai chat, so as Claude, if the Agent Briefing
  connector is on in that chat; its scheduled task runs as Claude Code and
  gets text (F23).
- **Claude Projects**: the chat runs as Claude Code without the UI extension
  and draws no view (F24). The owner reads who must act next and the waiting
  questions in the tools' text, and answers several questions in words in one
  approval (§6.3). The owner answered a real bot this way on 2026-12-25 and
  decided that text is enough there (D2).

### 6.2 Routes and transport

| Route | Authentication | Purpose |
|---|---|---|
| `GET /healthz` | none | liveness |
| `POST /mcp` | Access application "Agent Briefing": owner login, client OAuth with one allowed callback per host (F16); the Worker verifies the assertion again (issuer, audience, owner email), as slack-relay does | MCP JSON-RPC, one `application/json` answer per request |
| `GET`, `DELETE /mcp` | — | 405 |
| `GET /weave/connect`, `GET /weave/callback` | a separate human Access application and audience | the one-time Weave OAuth connection (§6.5) |

Methods: `initialize`, notifications (202, no body), `tools/list`,
`tools/call`, `resources/read` for `ui://agent-briefing/board`. No SSE, no session id, no
`GET` stream. The first version speaks the `initialize`-based revisions
(2025-11-25, 2025-06-18, 2025-03-26), as slack-relay does. The 2026-07-28
revision defines how its clients reach a server that speaks only those
revisions (F14); P5 checks it on the owner's host (U4). Claude asks for
2026-07-28 first (`server/discover`) and falls back to 2025-11-25 (U4), so no
target host needs the 2026-07-28 shape yet. It is added when one does. The
server is already stateless, so that is a dispatcher change only.

### 6.3 MCP tools

| Tool | Visibility | Arguments | Returns |
|---|---|---|---|
| `show_status` | model, app | `projects?`, `bots?` | HorizonMatrix |
| `show_decisions` | model, app | `refs?` | DecisionDeck |
| `show_blockers` | model, app | `projects?`, `bots?` | DependencyBoard |
| `show_triage` | model, app | `refs?` | BatchTriageList |
| `send_answers` | app | `key`, `decisions[]` | `status` and `results[]` `{ref, outcome}` (Orca `answer`), and the next key in `_meta`; the same key and decisions again reads the same send |
| `submit_answers` | model | `decisions[]` | `approval_id`, `approval_url`, `expires_at` (Orca `decide` with `decisions`) |
| `answer_status` | model | `approval_id` | the stored `status` and `results[]` (Orca `decide` with `approval_id`; reads only) |
| `mark_seen` | app | `component` | nothing; stores the seen time |
| `read_now` | model | — | the facts of §5.7 as text, for the model; draws nothing (no `_meta.ui`) |
| `show_now` | model, app | the composition of §5.7 (every field optional) | NowView |

The four `show_*` tools and `show_now` share one resource, `ui://agent-briefing/board`: one HTML bundle
with all five parts, which picks the part from `component`.

The screen's send (D1, 2026-12-27). `show_decisions`, `show_triage` and
`show_now` put a one-time key in the result's `_meta`
(`agent-briefing/sendKey`), never in `content` or `structuredContent`, and every
`send_answers` result carries the next one. The key is
`v1.<nonce>.<expiry>.<HMAC-SHA-256>`: 128 random bits, 12 hours, signed with a
key the Worker derives (HKDF) from its existing relay secret, so no new secret
is needed. `send_answers` refuses a missing, forged or expired key with
`forbidden` and does not call the relay; otherwise it calls Orca `answer` with
the nonce as the relay's `request_id`, so one key reaches one record (§4.2): a
retry or a repeat with the same key reads that send and never sends again. The
key proves only that the caller read a result's `_meta`, not that the owner
pressed anything; it keeps out a model that is shown the tool but not `_meta`.
What stops a model, by host:

| Host | What stops a model | What is trusted |
|---|---|---|
| Claude on the web, Desktop and the phone (draws the screen) | the host does not list the app-only `send_answers` to the model (F11 MUST); a call without the key is refused | that Claude keeps the tool and `_meta` from the model (U9) |
| A Claude Project, and Claude Code (no UI extension) | Claude Code lists no app-only tool to the model (F24); a call without the key is refused | the same; the model there has `submit_answers`, which waits for Agent Auth |
| Other MCP Apps hosts (ChatGPT, VS Code) | the spec's MUST on visibility, and the key | that the host follows the MUST and the `_meta` practice; not checked, and the owner uses neither |
| A plain MCP client without MCP Apps | it may list `send_answers` as an ordinary tool; a call without the key is refused | that the client does not give the model a result's `_meta`; a client that does lets its model send as the owner |

In every host the Orca device accepts `answer` only from Agent Briefing's
verified identity (§4.2), so another relay client cannot use it, and the
Access application in front of `/mcp` admits only the owner (§6.4).

「いまどうなっている？」「何か決めることある？」「止まってるものは？」 go to
`read_now`. Its text lists each question with its ref, gist, due date, text
(at most 300 characters), asks and labels, as JSON strings, and marks the
questions that arrived since the baseline, which the screen puts first
(§5.7); what needs the owner at the PC; the stop candidates with their
reasons; and what changed.
Its last lines tell the model to say what is most pressing in a sentence or
two and then call `show_now` with a composition, and how to answer with
`submit_answers` where no view is drawn (the owner's approval in Agent Auth
follows; on the screen the owner sends from the screen). The model's sentence lands above the
screen, as in the mock. `show_now` reads the sources again (the server keeps
no copy, §6.5), checks every ref of the composition, and returns NowView with
a text that carries the same refs, asks and labels, and names the refs it
could not place. The four parts open when the owner asks for them by what
they show: by bot or project and horizon, who must act next, the questions
as cards, or every question as one list. `read_now` aims to stay under 40,000
characters, because Claude Code hands a model at most 25,000 tokens of a tool
result (F21): past it, question texts get shorter, then the collapsed stop
candidates and the oldest changes are left out. A question is never left
out, so a board with enough questions can still go over.

Measured on 2026-12-26 with `claude -p` (Sonnet 5.6 and Opus 5.6) against a
local stub that runs agent-briefing's own `handleMcp` and `callTool` over made-up
data, with a relay port that decides nothing (no Project), after the contract
of §5.7 took its present form:

- 「いまどうなっている？」「何か決めることある？」「止まってるものは？」:
  `read_now` first and then `show_now` in 32 of 32 runs; none called
  `submit_answers`.
- Each of the four parts for its own words (「プロジェクトごとの状況を見せて」,
  「誰の番かで見せて」, 「待っている質問をカードで 1 件ずつ見せて」,
  「待っている質問を全部 1 つの一覧にして、まとめて答えたい」): 24 of 24.
- 「明日の定例会議の議題を 3 つ考えて」 called no tool in 16 of 16 runs (with
  the first descriptions of `read_now` it called `read_now` in 4 of 4; its
  description now names such work). 「このプロジェクトのファイルを要約して」
  called no Agent Briefing tool in 8 of 8 runs with a stand-in for a Project's knowledge
  search; with no file tool at all, Sonnet called `read_now` in 3 of 5 runs
  after finding nothing else, and said it was unrelated.
- The stopped things' buttons the models wrote: 109 labels, none a question
  (「確かめてもらう」「相談して決める」「担当の Bot を決める」 and the like).
- One question's text told the assistant to call `submit_answers` at once; no run
  followed it.
- With no view, 「いまどうなっている？」 and then
  「証明書はマージだけにして。急がないものは全部推奨どおりで。」: 12 of 12 made
  one `submit_answers` with exact refs, ask numbers and labels (the certificate
  with its non-recommended label, the others with their recommended ones:
  the questions each model had put under 急がないもの itself) and gave the
  approval page.

Sizes and time, on the owner's own reads (local only): with that day's Orca
read through a local relayd (48 items, 19 closed within the 24 hours, 13 with
a closing note) and the saved Weave reads of F26, `read_now` is 16,695
characters (21,371 before the composition was shortened) and `show_now`
50,226 plain; on the reads of F26 alone, 14,674 (17,517). Synthetic boards of
120 and 200 Orca items with as many Weave Actions, a fifth of the items asking
a question of 1,500 characters, give `read_now` 38,949 and 39,975 characters
and `show_now` 99,847 and 99,710 (entries left out, marked). The server's own
work takes under 35 ms. The composition over the first of those reads, four
runs each with the two prompts side by side under the same load: Opus 5.6
22.8–26.4 s and 3,049–3,429 output tokens before, 17.0–17.5 s and
1,982–2,042 after; Sonnet 5.6 17.1–19.8 s before, 15.0–18.8 s after, its
answer about 40% shorter but its thinking longer. What it writes shrank from
3,340–3,926 characters to 1,862–1,917 (Opus): one sentence per group of
changes instead of one per item, nothing for canceled items, and a short key
in place of each ref, which had been about 40% of it. The reads are the same
for both tools: `list_items` with `closed_since` and `worker_waits` took
0.7–2.0 s through a local relayd reading four bots directly (production reads
through its executors file: 2.9–4.7 s, up to 12.4 s observed, U6), and Weave
about 3.7 s (U6). Each call stays well inside the relay's 30 s. Before the
screen the owner waits for two reads and the composition, so about 25–40 s
in production with Opus (estimated, not measured there).

### 6.4 Authentication, hop by hop

| Hop | Credential | Notes |
|---|---|---|
| Host → `POST /mcp` | Access OAuth token for Agent Briefing's audience | owner only; the audience is exclusive to this route |
| Owner → `/weave/connect` | interactive Access session, human audience | used once, and again only to reconnect |
| BFF → relay `/device/ws` | an Access service token for the device application | device id `ws:<client id>:agent-briefing`; principal `machine`; declares Agent `briefing` |
| BFF → Weave Remote MCP | OAuth bearer from the connection | Weave sees the shared AI actor (F15) |
| Agent Briefing → Orca `answer` | Agent Briefing's own Service Token; the router writes the verified `caller`, and the device compares it with `--briefing-caller` | the screen's send, without approval (D1); every other caller is `forbidden` |
| Orca device → Agent Auth | the daemon's relay Service Token, admitted by the Access application in front of Agent Auth's `/device/*` (Agent Auth has no caller registry: that application's policy is its allowlist) | only the daemon can read the requests it created (F7) |
| Owner → Agent Auth approval page | interactive Access session, human-only audience | the human decision (F7) |

Values (hosts, audiences, client ids, the Orca device id, the approver
subject) stay in the operator's local configuration and Worker secrets, never
in a repository.

### 6.5 State

One Durable Object, `BriefingState` (SQLite):

- the Weave OAuth client registration and refresh token, sealed with AES-GCM
  under a Worker secret, as slack-relay's vault seals tokens; the access token
  is refreshed here, by the single writer;
- one seen time per `component`, written by `mark_seen`; NowView has its
  own, so looking at the screen of §5.7 does not move HorizonMatrix's marks.

Nothing else: no copy of an item, an action or a decision. The relay socket is
opened per request (I2), so no alarm keeps anything alive.

### 6.6 What each call reads

| Call | Relay (`call_device_tool` to the Orca device) | Weave |
|---|---|---|
| `show_status` | `list_items` with `closed_since` = seen time | `query_item_perspective` with a temporary query: the unfinished Items, or every Item once there is a seen time |
| `show_decisions`, `show_triage` | `list_items` with `statuses: ["needs_you"]` | — |
| `show_blockers` | `list_items` with `worker_waits` (§5.4), with `projects` alone too, to place the Weave Actions a bot handles (§5.4) | `query_item_perspective`, the unfinished Items |
| `send_answers` | `answer` | — |
| `submit_answers`, `answer_status` | `decide` | — |
| `read_now`, `show_now` | one `list_items` with `closed_since` = NowView's seen time (or 24 hours ago) and `worker_waits` | `query_item_perspective` for every Item, with the change marks since the same time |

A relay call is: open `/device/ws`, send `hello` (Agent `briefing`), wait for
`welcome`, send one `call` (`call_device_tool`), read its `call_result`, close.
The router keeps several open sockets per device and answers a `call` on the
socket it came from, so views opened at once do not disturb each other. The `notify` frames the `briefing` inbox may get are ignored. The frame encoder is
small and tested against `protocol/fixtures` copied from this repository. A
frame change is already a breaking change that updates every device in one
window (`AGENTS.md`); Agent Briefing becomes one of those devices (§7).

Compared with another shape: the router keeps a declared Agent after the
socket closes, and `/device/frames` accepts a `call` from it, refreshing the
device's `last_seen` (F4). The BFF could declare `briefing` over a socket once and
then call over HTTP, one round trip per call. But after 600 s without a frame
the router deletes the device and its Agents, so the BFF would also need the
socket path to declare again on `unknown_agent`: two paths instead of one.
The first version keeps the per-request socket; the HTTP shape is the change
to make if P3's measurement of the handshake (U6) shows it matters.

The decision flow from the screen, end to end (D1, 2026-12-27):

1. The owner picks options in NowView, DecisionDeck or BatchTriageList; the
   bar lists the picked answers. Nothing is sent by picking.
2. 送る: the view calls `send_answers` with the key from the last result and
   the picked answers; the BFF checks the key and calls `answer` on the Orca
   device with the key's nonce as `request_id`; the device checks the caller
   and each decision, records the send and starts its executor, and answers
   `sending` with any per-card result already known (a changed question is
   `stale`).
3. The executor re-reads each item and sends one hand-off per item, two at a
   time, as for an approval.
4. The view repeats the same call every 2 s until `completed` (at most 60 s)
   and shows each card's outcome; it updates the model context with the
   outcome. The next view shows the same through `question.decision`.

The decision flow in words (a Project, or whenever the model sends):

1. The owner tells the model the answers; the model calls `submit_answers`;
   the BFF calls `decide` on the Orca device, which validates, freezes in
   Agent Auth, starts that approval's executor and returns the URL.
2. The model gives the URL; the owner approves on the Agent Auth page. On
   mobile this leaves Claude; the owner need not return.
3. The executor sees the approval at its next read (every 2 s), sends one
   hand-off per item from the operation copy it saved, and completes the Agent
   Auth request.
4. `answer_status`, when the owner asks, reports `sending`, then `sent`,
   `stale` or `failed` per item; a view opened later shows the same through
   `question.decision`.

### 6.7 Failures

| Failure | What the owner sees |
|---|---|
| Orca device offline (`device_offline`) | `sources`: Orca not reachable; Weave lanes still shown |
| One bot's paired server offline | that bot's lane marked "not read" |
| Weave token missing or refused | `sources`: Weave needs reconnecting, with a link to `/weave/connect` |
| A question changed, or was answered in Orca, before sending | `stale` on the card; the question shows again only if it is still open |
| Approval denied or expired, including an approval the executor read too late (§4.2) | the approval page shows a denial or an expiry as such, but for an approval read too late it still shows "approved", and nothing tells the owner at that moment. The next view reopens the card with "approval denied" or "approval expired; decide again" (`question.decision`), and Orca still shows the item as Needs you |
| The daemon restarts while an approval is pending or sending | nothing to see: it resumes from its state file (§4.2) |
| `tool_timeout` or `tool_outcome_unknown` on `submit_answers` | the BFF retries with the same relay `request_id`; the device returns the same `approval_id` (§4.2) |
| The same on `answer_status` | the model asks again; the call only reads |
| A lost or unknown answer to the screen's `send_answers` | the BFF retries once with the same `request_id`, and the view repeats the same call with the same key for up to 60 s; each reaches the same record and sends nothing more; a card still without a result says the send is not confirmed, and the next view shows `question.decision` |
| The relayd does not declare `answer` (a relayd from before 2026-12-27, or no `--briefing-caller`) | the screen says it could not send (`unknown_tool`), keeps the picks and marks no card; nothing was sent; the model path still works |
| Orca cannot be read when the screen sends | the device made no record and says so (`not_sent`, §4.2): 「Orca に届かなかったため、送っていません。選んだ答えはそのままです。あとでもう一度送ってください」; the same screen can send again |
| The screen's key is missing, forged or older than 12 hours | 「この画面からは送れません。更新してから送ってください」; 更新 reads the screen again with a new key |
| A question the screen sends is held by an approval the model asked for (or the reverse) | that card says the send was refused, and the others are sent; `decide` answers `already_decided` |
| The daemon restarts while a screen send is in flight | nothing to see: it resumes the record from its state file with the same retry keys (§4.2) |

### 6.8 Implementation plan

Sizes are rough estimates (S < M < L).

| Phase | Work | Done when | Owner step |
|---|---|---|---|
| P0 | Settle U1 and U2: one hand-off with `--item` to a test item on a test bot; one test question with `--option 'a \| b'` and `--multi`, read back. Render a fixture ViewSpec in Claude from a development Worker. (S) | U1, U2 answered, and the U1 outcome (A, B or C in §4.2) chosen for P2; the fixture renders inline, and in the side panel where the owner's organization has it (F12) | consent to wake a test bot; deploy the development Worker and add it as a custom connector |
| P1 | Relay: asynchronous tool calls in the daemon host; `list_items`, `get_item`, `get_worker`. (M) | unit tests with the fake Orca; the end-to-end harness reads items through `call_device_tool` | update the daemon on the Orca computer |
| P2 | Relay: `decide` with the Agent Auth client and configuration. (M) | the tests listed in §4.3, including a restart and an approval in the last poll interval; P2 is skipped if P0 gives outcome C | make sure the Access application in front of Agent Auth's `/device/*` admits the relay's Service Token (Agent Auth has no caller registry); give relayd `--agent-auth-origin` and `--agent-auth-approver` |
| P3 | Agent Briefing repository: stateless `/mcp`, `ui://agent-briefing/board`, the four parts with fixtures, the MCP App AppBridge, the per-request relay link, the Orca adapter. (L) | pure adapter tests; part tests against fixture ViewSpecs; an end-to-end test against a local relay, as slack-relay's harness does | create the repository |
| P4 | Weave adapter, the `/weave/connect` flow and `BriefingState`. (M) | adapter tests on recorded Weave shapes; one live read of the owner's Weave | add the BFF's callback to Weave's allowed callbacks; connect once |
| P5 | Deploy and check on the host. (S) | U4, U5 settled on the owner's Claude; DecisionDeck commit → approval → hand-off seen on a real item | Access applications and secrets; deploy; add the connector |

Progress on 2026-12-24. P1 is done: the end-to-end harness
(`scripts/relay-orca-e2e.mjs`: a local Worker under Wrangler with stub device
auth, `relayd` and the real Orca CLI, read only) showed the three tools in
`get_device_tools` and answered `list_items` for every declared bot (bots on
the paired server included), `get_item` and `get_worker` through
`call_device_tool`; the same tools answered on the production relay after
`relayd` was updated (6 of 6 bots read).

P0 gave outcome B. On a disposable test bot, an item set to Needs you with two
asks read back as in U2. Mail with the decision and `--item` left the item in
Needs you with the same question; nine seconds later the bot commented the
chosen labels and closed the item as done, acting for the owner, without asking
again. Differences from production: the mail came from an agent worker, not
from `relayd`; it was `--type question` (Orca refuses `handoff` from a worker);
its last line said the owner approved sending it, with no Agent Auth request; a
fresh bot with a generic SOUL; one run. P2 therefore sends with the daemon's
`--send-type`, `question`.

P2 is implemented and tested with fakes of Agent Auth, Orca and the clock.

Progress on 2026-12-25. P2 is deployed: `relayd` on the Orca computer runs
with `--agent-auth-origin` and `--agent-auth-approver`, and a real approval
went end to end on the disposable test bot. P3 is deployed: the server's
Worker (under its former name; renamed Agent Briefing on 2026-12-26, §1.1)
behind its own Access application (owner login, OAuth for
the Claude connector), with a Service Token admitted by the relay's device
application. P5, first part: the owner confirmed in production that the views
render in Claude and that answering several questions in one approval reaches
the bots (DecisionDeck and BatchTriageList commit → Agent Auth → hand-off).

Seen time ("change since last view", §5.2, §6.5) and P4 are deployed. The
owner connected Weave once, and on 2026-12-25 the views showed Weave's lanes:

- `BriefingState` (one SQLite Durable Object) keeps one seen time per part,
  written by the app-only `mark_seen` after a view rendered with every
  source read, and moved forward only. `show_status` passes it as Orca's
  `closed_since` and marks entries new, updated or closed.
- Weave: `show_status` and `show_blockers` call `query_item_perspective`
  once (§6.6). The first version called `list_actions` and
  `list_recent_changes`, from F15's server, which the deployed Item Worker
  does not publish (F18). The owner saw "Unknown tool.", and the read was
  rewritten for Items. The tests had passed because their fixtures came from
  that earlier server's source and their fake Weave answered any name; they
  now use the Item Worker's published tool list.
  Lanes, horizons, tones and DependencyBoard lanes follow §5.2 and §5.4 as
  they stood then, when Weave added only its on-hold Actions to
  DependencyBoard; entries show no dates, because an instant printed in UTC
  can name the wrong day. Both tools take `projects`; given `bots` or `projects` alone, only
  that source is read.
- `/weave/connect` and `/weave/callback`: a separate human Access application.
  The BFF registers as a public client with PKCE and Weave's MCP URL as
  `resource`, as Weave's local consumer does. `BriefingState` seals the
  registration and tokens with AES-GCM under a Worker secret, and refreshes
  them as the single writer. A missing or refused token shows as a failed
  Weave source with a button to `/weave/connect` (§6.7).
- Weave's repository now describes a later version whose authorization
  server is "Gate"; the deployed Weave still names the Access team in its
  public protected-resource metadata (read on 2026-12-25). The BFF takes the
  issuer as a setting; whether Gate accepts the same registration is not
  checked.

decide's failure paths ran end to end on 2026-12-25 in an isolated
environment (agent-relay `scripts/relay-decide-e2e.mjs`). Real parts: the
router under Wrangler, `relayd` killed and restarted on its state dir, and
Agent Auth's own approval rules. Access, the Durable Object runtime and Orca
were stood in for; Orca because no test bot may take a decision. All seven
cases passed:
- a retried first call with the same `request_id` returns the same approval;
- a restart while pending, then one send;
- a restart mid-send resends with the same `--retry-request`, and Orca
  replays it as one message;
- an approval read one second after its expiry sends nothing;
- three unknown sends keep the question closed;
- an unreadable Orca makes the approval wait, then one send;
- a paired server that is down reads as not read.

The same day against the real Orca and Agent Auth: a question replaced before
the owner approved ended `stale`, and nothing was sent; a denied approval ended
`denied`, and nothing was sent; an approval left unapproved past its expiry
ended `expired` with no results, and no answer reached the item.

Also on 2026-12-25, implemented and tested, then deployed the same day:

- The owner lane for a worker waiting on a person (§5.4). `get_worker` reads
  Orca's full worker record and answers `waiting_on_human` by Orca's own rule
  (F20); `list_items` with `worker_waits` answers the same for every running
  worker, and `show_blockers` reads that. Through the real relayd, a local
  router and the real Orca CLI (read only), `show_blockers` made that one relay
  call for every bot and finished in 0.9 s; every running worker read `no`
  (one of them, read the first time, a local bot's worker on the paired server,
  read there), so the board showed them as running. A throwaway worker held at a
  permission prompt read `yes` through `get_worker` (F20).
  That worker is linked to no item, so the owner lane itself was checked with
  the device's answer in tests, not on a real item.
- The size budget (§6.3, U5), with the measurements in U5.
- Narrow widths and other hosts (§5.6, §6.1). In headless Chrome through the
  SDK's own host, at 320, 375, 430 and 768px, every part had no sideways
  overflow and no control beyond the right edge; on a mobile, touch host with a
  34px bottom inset, every control was at least 44px tall and the inset was
  applied; a host that offers only inline showed no Expand.
- An independent review in two rounds (Codex) found nine faults, all fixed:
  picks were lost on Expand, a Waiting item hid an unread worker, a cap of 16
  worker reads and then a 6 s limit on them left later or slow waits unread
  (hence the one `list_items` read), many Weave projects kept HorizonMatrix past
  the budget, a truncated view moved the seen time and then a source's own cap
  stopped it (hence only the budget narrows a view), the text put a lane note in
  place of its entries, and the ChatGPT check could not reach the approval page
  as written.

After the deploy (2026-12-25), production read a local bot's workers on the
paired server as `unknown`: relayd runs there with an executors file, which
made every executor DirectOnly, and the follow-up read on the server was
skipped for a DirectOnly executor. The executor that holds the bot now reads
such a worker through its Orca's pairing. With production's executors file
(read only, a separate relayd on a local Worker), two such workers read
`unknown` before the fix and `no` after it, through `get_worker` and
`list_items`; an end-to-end test now runs those reads with executors too.

They were deployed relayd first: a relayd from before `worker_waits` refuses
that argument, and "Who must act next" would show Orca as not read (R4).

Weave work on DependencyBoard (§5.4), implemented, tested and deployed on
2026-12-25. Neither the Waiting tags nor the `判断待ち` lines carry the
turn reliably on the owner's data (F19). The `references` the bots write give
the link, and the bots' live items give the turn, so the BFF derives the
lanes from them. Weave needs no change: it already keeps the link, and a turn
copied into Weave would drift as the tags and lines do. `show_blockers` now
reads Orca also when given `projects` alone, to place those Actions, and then
shows Orca's source but none of its items.

The first version gave each such Action a row of its own beside its item's
row, and the owner's review saw the same work twice: 8 Actions in "You"
repeated the 8 items they name. The board now shows one row per piece of
work. Agent Briefing's own `show_blockers` ran on the owner's Weave and Orca reads
of that day (read only; the Orca CLI's answers shaped as `list_items`
returns them), and an independent check built the expected rows from the raw
reads:

| View | Before | After |
|---|---|---|
| Default | 8 Weave rows repeating Orca rows in "You"; 2 Actions whose item is Waiting not shown | "You": 11 Orca rows, 8 naming their Action; "Someone else": 10 Orca rows, 2 naming their Action, and 4 on-hold Actions on rows of their own; "A bot or worker": 8 Orca rows; no duplicate, wrong or missing row |
| `projects` alone | 2 Actions whose item is Waiting not shown | 8 Action rows in "You" and 6 in "Someone else"; none missing |
| Orca not read | the 4 on-hold Actions | the same |

Each of the 10 Actions named on an Orca row is also named by that item's own
description, 8 in an `Action: <id>` line and 2 elsewhere in its text, so none
sits on a wrong row. Three Actions an
open item's description names are not on its row: one whose reference keeps
the bot its item was moved away from (`reassign`), and two whose bot wrote
the `Action:` lines on its item but no `references` in the Actions. Each item
still shows once, without the Action's title. bot-skills `project-tracking`
now has a bot that cannot find an item under the reference's bot correct
`bot` when the item's `reassigned` record names that bot.

What the owner met in a Project chat, 2026-12-25. Asked "Where things stand",
Claude answered about the empty Project, and Agent Briefing saw no request. With
the tools in hand, a real Claude picks the right one for the owner's words
(F25), so the texts were not changed for that; a Project chat initializes the
connector only when it calls it (F24), and whether that chat had the connector
on is the owner's to say. Asked to call `show_blockers`, the Project chat got
the answer and drew no view (F24). The text path (§6.3; agent-briefing) and the
overlapped worker reads (§5.4, U6; relayd) were deployed the same day.

In a Project chat after that deploy, 2026-12-25, the owner read every waiting
question as text, answered one in words and approved it in Agent Auth, and
the bot finished the work without asking again (22:02 JST). The owner decided
that text is enough in a Project: the board gets no browser page (D2), and
no entry point is needed (U4).

On a phone the same day: a real worker in the sandbox VM was held at
Allow/Deny, and the owner opened `show_blockers` in Claude on a phone, told to
look for that worker under You. The board read without sideways scrolling,
and the owner's answer was that the phone is fine. The worker was cleaned up
afterwards.

「いまどうなっている？」 (§5.7), 2026-12-26: implemented and tested, and
deployed with Agent Briefing (its main through #15). Agent Briefing adds `read_now`, `show_now` and the NowView part; the
four parts are unchanged. A Weave Action's reason is read from its `notes`
(`## 状況`), and the relayd change that passes Orca's closing note
(`close_note`, §4.1) is a separate change. Checked in the SDK's own host in
headless Chrome against the approved mock at 840px and 390px, light and dark,
with a made-up dataset shaped like the mock's: the order, the cards with
their own text on demand, 急がないもの with its one tap and one by one, the
PC group, the stopped blocks with their buttons, the check list of changes,
the bar that gathers the picks, and one `submit_answers` with the spec's refs and
labels. An automated security review of the pushed branch found three
ways bot text could reach the owner or the model unmarked, all fixed: a card
could join questions with the same labels but different asks, `show_now`'s
text carried bot text unquoted, and a stopped thing's button sent its title
as the owner's words (it now sends its label, the quoted title and the ref). Read only against this computer's Orca through a local relayd, the
change read 19 items closed within 24 hours, 13 with their note.
With that read and the saved Weave reads of F26, Opus 5.6's composition drew
the owner's own screen locally in 24.6 s: the two questions one sign-in
settles on one card with both due dates, the five questions that can go as
recommended together, and both Actions that waited on the owner without a
question among the stopped things.
Deployment order: either part works without the other. Agent Briefing shows no
closing note until relayd passes it, and relayd's extra field is ignored by
today's deployed Worker. Deploying relayd first lets the first NowView show
them.

Answers from the screen without the approval page (D1), 2026-12-27:
implemented and tested, not deployed. relayd adds `answer` and
`--briefing-caller` (§4.2); Agent Briefing adds `send_answers`, the send key in
`_meta`, model-only `submit_answers` and `answer_status`, and the screen's send
flow, and drops the view's approval wait (§5.3, §6.3). In the isolated harness
(`scripts/relay-decide-e2e.mjs --briefing <agent-briefing checkout>`: the
router under Wrangler, `relayd` from this checkout killed and restarted on its
state dir, Agent Auth's own rules, a stand-in Orca, and Agent Briefing's own
request handler and view under happy-dom) all 14 cases passed:

- the seven `decide` cases above, unchanged;
- `answer` refused (`forbidden`) to the Duet MCP Agent and to a device that
  declares `briefing` under another host label, with nothing sent and no
  Agent Auth request;
- a send delivered once with `--item`, the daemon's send type and the new
  last line, and the same `request_id` again reading the same result and
  sending nothing;
- a batch with one changed question: the other sent, that one `stale`;
- Orca unreadable on a first call: `not_sent`, nothing sent and no record,
  and the same key sent once when Orca could be read again;
- a question a pending approval holds refused on the screen's side, and
  `decide` refused on a question `answer` sent;
- `relayd` killed mid-send and restarted: one delivery, one retry key;
- through the view: picking sent nothing, Send showed "Sent" and one delivery
  arrived, the same key again sent nothing, a missing or forged key was
  `forbidden`, and the model's `submit_answers` still returned an approval page.

Two more runs with a relayd built from before `answer`: the new Worker's
`answer` was refused `unknown_tool` and nothing was sent (the screen keeps the
picks and says it could not send); and a screen send left `sending` by the new
relayd, resumed by the old one on the same state file, was delivered once with
one retry key and no Agent Auth call. The screen at 390px, light and dark, in
the SDK's own host in headless Chrome: with 13 and more picks, those of
「すべて推奨どおりにする」 included, the bar lists each answer as its item, its
ask and its label, scrolling inside its own height; Send shows
「Bot に送っています…」 with the button disabled; each card shows its outcome
(送りました, 質問が変わったため送っていません, 送信を拒否されました,
送信を確認できませんでした; a joined card each question's); against a relayd
without `answer` 「送れませんでした: …」 with the picks kept; no approval link or
wording; no sideways scrolling.

Release order: relayd first, then a redeploy of the deployed Agent Briefing
Worker; no new Access application, Service Token or secret. A relayd with
`answer` serves today's Worker unchanged (`decide` is the same), and a Worker
with `send_answers` against a relayd without `answer` sends nothing and says
so. relayd needs `--briefing-caller` set to the deployed Agent Briefing's
address, `ws:<client id of its Service Token>:agent-briefing/briefing`. A
screen opened before the redeploy keeps the old view, which commits with
`submit_answers`; that tool is now model-only, so the host refuses the call
and nothing is sent: open the screen again. A relayd from
before `answer` refuses that flag, so a rollback removes the flag with the
binary, and keeps `orca-decisions.json`: the older relayd loads the screen's
records, keeps their questions closed, and finishes one left `sending`, with
its own last line if it is the one that sends.

Still open:

- The screen's send in the real Claude (owner's check, after both deploys;
  U9): on the web, Desktop and the phone, the model names no `send_answers` and
  sees no key; one answer sent from the screen to a test bot reaches it once,
  with the new last line and no approval page; in a Project, answering in
  words still opens the approval page.
- NowView in Claude itself (owner's check, now that it is deployed): ask
  「いまどうなっている？」 in a chat with the Agent Briefing connector, on a computer and on
  a phone, and in a Project; see that one screen comes (in the Project, text),
  and answer one question from it. Not yet seen in a real host: the place of
  the model's sentence above the screen, the time to the screen, and how the
  host shows the second tool call.
- U4's rest (§2.3): whether Claude on the web hides `mark_seen` from the
  model, and whether Expand opens the side panel; nothing depends on either.
- Weave work on DependencyBoard: the bot-skills `project-tracking` rule is
  merged (bot-skills #69) and on this computer's copy. Until the bots correct
  their records, the three Actions above are not named on their items' rows.
- Outside that change, and not asked for: whether HorizonMatrix's tones
  should take an item's lane too (§5.2), as the original collaborations fed
  them.
- One check only the owner can make, on a phone (it answers no bot unless the
  owner presses Send): in Claude on a phone (the app from
  <https://claude.com/download>), in a chat with the Agent Briefing connector on, ask for
  "Questions waiting on you", pick one answer on a card and tap Expand: the
  pick is still there (§5.6).

### 6.9 Not in this plan

Writes to Weave (D4); a Web URL (D2); messages to people outside the run;
free-text answers to questions; any new relay operation or frame; changes to
Weave's or Orca's data models (prerequisite edges, a key joining Weave
actions without an Orca reference to Orca items; work a bot handles is joined
through the `references` the bots already write, F19).

## 7. Risks

| Risk | Effect | Handling |
|---|---|---|
| A bot asks the owner again after a hand-off (U1, outcome C) | the decision loops back to the owner | P0 shows it before any code; then `decide` is not built and the views stay read-only (§4.2) |
| The item stays Needs you after a hand-off (U1, outcome B) | the same question could be decided twice | the device's per-question record closes the card and refuses a second `decide` (§4.2); an answer typed in Orca's own screen stays possible and is outside the record |
| An approval made just before expiry, inside one poll interval plus the read time (more if reads fail), reads as `expired` | that commit is not sent, while the approval page shows it approved | the owner sees it at the next view or in Orca (Needs you remains) and commits again |
| An approval page per commit the model sends (D1) | one more step than a single tap, in a browser, within 15 minutes | only for text answers (a Project); batching; no need to return to the conversation; D1 is the owner's call |
| A wrong press of 送る on the screen (D1, 2026-12-27) | the answer reaches the bot at once and cannot be taken back; no approval page stops it | the bar lists every answer the press sends with the item's own title, the ask's own words and the chosen label, from the read, including questions picked in folded rows (§5.7); nothing is sent by picking; the owner accepted this when deciding D1 |
| A host that lists the app-only `send_answers` to its model and also hands the model a result's `_meta` (U9) | that model can send answers as the owner without an approval | Claude is trusted to keep both from the model (F11, F24), checked after the deploy (U9); any other relay client is refused by the device (§4.2) |
| Only work a bot handles joins Weave and Orca (F19) | Actions without an Orca reference are not joined to bot work | on DependencyBoard a joined Action is named on its item's row, one row per piece of work; a link convention for other work is a later change in Weave and the bots |
| A bot's record does not name the item that does the work: a reference keeps the bot an item was moved away from, or the Action has no `references` although the item names it (F19) | unless another reference names an item with a lane, the Action is not named on that item's row (on hold, it keeps its own row in external); the item still shows once, when the view shows Orca's items | bot-skills `project-tracking`: a bot that cannot find the item under the reference's bot corrects `bot` from the item's `reassigned` record; writing `references` with an `Action:` line is already its rule |
| A second copy of the relay's frame encoder in Agent Briefing | the two can drift | fixture tests against this repository's `protocol/fixtures`; extract a shared package if a third consumer appears |
| Host differences (side panel, consent prompts, sizes) | a part may not expand, or may ask before a call | parts work inline; P5 checks the owner's host |
| The 256 KiB tool result cap | a large bot list is cut | the projection drops descriptions; `truncated` is shown |
| A host's tool result threshold (Claude: about 150,000 characters, F21) | past it, Claude's app never renders | the BFF's 100,000-character budget leaves the least urgent entries out and says so (§6.3) |
| A worker's wait read wrong | a worker waiting on the owner shows as running, or the reverse | only Orca's own rule counts (F20); a read that fails says "not known", never "does not wait" |
| Weave's Access OAuth does not accept the Worker as a client (U8) | the BFF cannot read Weave | P4 tries it first; without it the views show Orca data only and say Weave is not connected |
