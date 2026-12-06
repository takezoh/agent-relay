# Agent Relay

任意のリモート MCP クライアントから、手元の Orca の Bot へ依頼を送り、返信を受け取るための骨格。
Muse はそのようなクライアントの 1 つにすぎず、実装は特定のクライアントに依存しない。
設計と実機確認の記録は `docs/design/design-20261206-muse-bridge.md`（当時の名称のまま残す履歴）。

**このリポジトリはまだ何もデプロイしていない。** Cloudflare のアカウント・DNS・Service Token・リソースは作っていない。`wrangler` も入れていない。

## 構成

```text
リモート MCP クライアント
        │ Remote MCP (OAuth) + Service Token
        ▼
server/   Cloudflare Worker + Durable Object (SQLite)
   ├─ src/index.ts         ルーティング → Device 認証 → DO へ委譲
   ├─ src/mcp.ts           JSON-RPC (initialize / tools/list / tools/call)
   ├─ src/durable-object.ts 単一の MessageRouter DO。SQL スキーマ、WS Hibernation、alarm
   ├─ src/core/*           純関数（routing / state / auth / idempotency / messages）
   └─ test/                vitest（workerd 上で実行。デプロイ不要）
        │ WSS (Cloudflare Access Service Token)
        ▼
daemon/   デバイスに 1 つ。LLM を持たない（Go、単一バイナリ）
   ├─ cmd/relayd/          run / inventory / doctor
   ├─ internal/config/     設定と境界の検証（トークンは出力しない）
   ├─ internal/wss/        WSS クライアント（再接続・heartbeat・失効）
   ├─ internal/localmcp/   127.0.0.1 限定の MCP サーバー（send_message）
   ├─ internal/relay/      常駐ループと port（DeliveryPort / ReplyPort / TransportPort / StatePort / Clock）
   ├─ internal/dispatch/   状態機械・ファイル永続 outbox・返信の記録と重複排除
   ├─ internal/device/     bot:<UUID> の解決（配送時に再解決）
   └─ internal/wire/       Worker と共有するフレームの型（契約は protocol/）
adapters/orca/   daemon が使う Orca CLI アダプタ（OrcaCliAdapter）。daemon/internal へは依存しない
protocol/        Worker ↔ Daemon の契約（JSON Schema / fixtures / version）。言語非依存
        ▼
Orca Runtime（Bot の一覧・受信・実行の正本）
```

Go の module はリポジトリのルート（`github.com/takezoh/agent-relay`）。`daemon/internal/*` は
`daemon/` の下からしか import できないので、`adapters/orca` から daemon の内部へ手が伸びないことは
Go の `internal` 規則で強制される。

登録単位は Device。Bot は Orca から動的発見し、配送時に UUID で再解決する。Bot 用の独自 Mailbox は作らない。

### 常設の推奨構成（返信は MCP tool、mailbox は opt-in）

```text
daemon ── send ──▶ Orca CLI（--on の解決・環境のサニタイズは adapter の中）──▶ Bot
   ▲                                                                          │
   └──── send_message(reply_to=…) ── Local MCP tool（127.0.0.1、常設に耐える）◀┘
          （opt-in のフォールバック: orca orchestration check による mailbox ポーリング）
```

- **主**: daemon が起動時と Bot 発見のたびに `orca bot tools add` で Local MCP tool（既定名
  `agent_relay`）を登録し、Bot は受け取ったメッセージの `reply_to` で `send_message` を呼ぶ。
  登録は daemon の責任で冪等（登録済みなら `toolNameTaken` を成功として扱う）。登録に失敗したら
  1 行の警告を出す。登録後に開始した Bot セッションで tool が使える。返信経路は `via: mcp_tool` として記録される。
- **従**: `AGENT_RELAY_ORCA_MAILBOX`（`--orca-mailbox`）を明示したときだけ、Orca の mailbox を
  `orca orchestration check --peek` でポーリングする。mailbox は端末に紐づく（terminal-only）ため、
  端末を閉じると返信が失われる。常設の構成では使わない。返信経路は `via: mailbox`。
- 同じ返答が両方の経路で届いても、1 件の返信として畳まれる（本文が同じで経路が違うものを重複とみなす）。
- mailbox を無効にしても設定エラーではない（警告も出さない）。tool 登録ができないときだけ警告する。

Durable Object は device ごとではなく 1 つの `MessageRouter`（DO 名 `router`）が全 device・全 message・bot スナップショットを持つ（理由は `server/README.md` の「設計書からの逸脱」）。

## Tool の契約

`tools/list` が返す 7 つ。引数はすべて `additionalProperties: false`。

| Tool | 引数 | 返すもの | 備考 |
|---|---|---|---|
| `list_devices` | なし | `devices[]`（`device_id`, `name`, `platform`, `connected_at`, `last_seen`, `connected`, `observed_at`, `stale`, `stale_reasons`, `last_refresh_error`） | 呼び出し元 Device のスコープのみ |
| `list_bots` | `device_id`(任意), `refresh`(任意) | `bots[]`（`device_id`, `bot_id`=Orca の UUID, `name`, `specialty`, `observed_at`, `stale`）, `devices[]` | Daemon の `orca bot list --json` スナップショットと観測時刻。`refresh` で再取得を要求（待ち上限 5 秒） |
| `send_message` | `bot_id`(必須), `body`(必須), `subject`, `reply_to`, `idempotency_key`, `bot_name` | `message`（下記）, `accepted: true`, `idempotent_replay` | **永続化してから返す**。202 相当。配送は非同期 |
| `list_messages` | `direction`(任意), `unread_only`(任意), `conversation`(任意), `cursor`(任意), `bot_id`(任意), `limit`(任意) | `messages[]`（挿入順）と `next_cursor` | 既定は Remote Inbox（Bot → Remote）。`direction: "sent"` で自分の依頼。未読の正は `read` |
| `get_message` | `message_id` | `message` | 他人の Device の id は 404（存在を漏らさない） |
| `get_message_status` | `message_id` | `message_id`, `state`, `terminal`, `attempts`, `orca_message_id`, `has_reply`, `last_error`, `expires_at` | 依頼のみ。受信メッセージは 409 |
| `acknowledge` | `message_id` | `message_id`, `read: true` | 受信メッセージを処理済みにする。冪等 |

`message` は依頼（`direction: "sent"`）と返信（`direction: "received"`）の 2 種類:

```json
{
  "message_id": "msg_0123456789ab",
  "device_id": "stub:client-id",
  "direction": "sent",
  "bot_id": "c915bfa1-c423-4deb-96f3-3552d45f0222",
  "bot_name": "Developer",
  "subject": "CI is red",
  "body": "…",
  "reply_to": null,
  "state": "queued",
  "attempts": 0,
  "orca_message_id": null,
  "last_error": null,
  "created_at": "2026-12-06T00:00:00.000Z",
  "updated_at": "2026-12-06T00:00:00.000Z"
}
```

```json
{
  "message_id": "msg_7f3a91c4d2e8",
  "device_id": "stub:client-id",
  "direction": "received",
  "reply_to": "msg_0123456789ab",
  "kind": "reply",
  "body": "LGTM",
  "read": false,
  "created_at": "2026-12-06T00:04:00.000Z"
}
```

**返信は依頼の `reply` フィールドではない。** 独立した `message_id` を持つメッセージで、1 依頼に
何通でも入る（回答・進捗・エラー）。`reply_to` は「どの依頼への返信か」を表す `msg_...`。`idempotency_key` は (Device, key) で一意で、同じ key の再送は**同じ message_id を返す**（`idempotent_replay: true`）。同じ key で内容が違えば 409 `idempotency_conflict`。黙って上書きしない。

## 状態遷移

```text
accepted ──▶ queued ──▶ dispatching ──▶ delivered ──▶ reply_received
    │           │            │  ▲            │
    │           │            ▼  │(retry)     │
    └───────────┴────────────┴──┴────────────┴──▶ failed / expired
```

- `accepted`: 受け取って永続化した（`send_message` が返る時点）
- `queued`: 配送対象。Daemon が繋がっていなければ待つ
- `dispatching`: `dispatch` フレームを送った（`attempts += 1`）
- `delivered`: Daemon が `orca orchestration send` の receipt（Orca の messageId）を ACK した＝**Bot が持った**（設計 F6。Bot の処理完了ではない）
- `reply_received`: `requestId` = 送った messageId の**最初の**返信が届いた（設計 F4 / F9）。2 通目以降は状態を変えず、別メッセージとして Inbox に入る
- `failed` / `expired`: 試行上限（既定 5）／TTL（既定 24h、alarm で判定）。返信だけは受ける

許可されない遷移は `MessageTransitionError`（`illegal_transition` / `unknown_state`）で止まる。終端状態からは出られない。定義は `server/src/core/state.ts` の `TRANSITIONS` が唯一の正。

## ローカルでの動かし方

Cloudflare も wrangler も要らない。

```sh
# Worker（TypeScript、vitest）
cd server && npm test

# Go 1.26（module はリポジトリのルート。daemon と adapters/orca をまとめて検査する）
go vet ./... && go test ./... && go test -race ./...
go build -o relayd ./daemon/cmd/relayd
```

Daemon を、サーバ無しで流れだけ確認する:

```sh
./relayd run --dry-run --url ws://example.invalid/ws/device
# hello を作り、dispatch を受けたら `orca orchestration send …` の argv を stderr に出すだけ（送らない）
```

`--dry-run` は CLI を起動しない。設定・常駐・秘密の置き場は `daemon/README.md`。

環境変数:

| 変数 | 意味 |
|---|---|
| `AGENT_RELAY_WS_URL` | Worker の `/ws/device`（必須） |
| `AGENT_RELAY_CLIENT_ID` / `AGENT_RELAY_CLIENT_SECRET` | Access Service Token。ヘッダに載る。ログへは書かない |
| `AGENT_RELAY_TOKEN_FILE` | Service Token を 0600 の JSON ファイルから読む（環境変数とは併用しない） |
| `AGENT_RELAY_STATE_DIR` | outbox と loopback トークンの置き場 |
| `AGENT_RELAY_SELF_BOT_ID` | このデバイス自身の Bot の UUID。一致したときだけ `--chat new` を付ける（設計 F3） |
| `AGENT_RELAY_ORCA_FROM` | 配送時に `--from` に渡す Orca handle |
| `AGENT_RELAY_ORCA_MAILBOX` | フォールバックでポーリングする Orca terminal handle |
| `AGENT_RELAY_REPLY_POLL_MS` | mailbox ポーリング間隔（既定 20000。mailbox を有効にしたときだけ意味を持つ） |
| `AGENT_RELAY_MCP_ADDR` | Local MCP の待受（既定 `127.0.0.1:8765`、ループバックのみ） |
| `ORCA_BIN` | `orca` の実体（既定 `orca`） |

`AGENT_RELAY_MCP_TOOL_NAME`（既定 `agent_relay`）で Bot に登録する MCP サーバー名を変えられる。
Worker 側の環境変数は `server/wrangler.toml` の `[vars]` と `server/README.md` の「デプロイ前に人やること」を参照。

## セキュリティ上の前提（設計 Phase 0 で確認した事実）

- **Device の同一性は Service Token からのみ決める。** メッセージの引数や `--from` の名乗りを権限根拠にしない。設計 F10 のとおり、Orca CLI の `--from` は素のシェルからは検証されない（名乗りであって認証ではない）。
- `DEVICE_AUTH` の既定は拒否。`stub` は明示的なローカル試験用で、`DEVICE_AUTH_STUB_CLIENT_ID/SECRET` が無ければこれも拒否する。`access-jwt` は `setAccessJwtVerifier()` で検証関数を差し込むまで拒否する。
- Daemon は Orca CLI をシェル文字列で組み立てない（実行ファイル + 引数配列、本文は stdin）。宛先は `bot:<uuid>` のみを受け付ける。
- Local MCP は 127.0.0.1 のみで待ち受け、起動時に生成する loopback トークン（0600）を要求する。
- `RELAY_ROUTER`（DO binding）が無いデプロイは `/healthz` 以外を 501 `router_unbound` で断る（設定漏れを黙って通さない）。

## Cloudflare へ出す前に必要な作業（人が行う）

1. **Cloudflare アカウントとプラン**の決定（Durable Object は SQLite クラス。無料枠の範囲を確認する）。アカウント ID はリポジトリに書かない。
2. **Durable Object の作成**（`wrangler.toml` の migration `v1` で `new_sqlite_classes`）。`wrangler` の導入はこのリポジトリでは行っていない（別タスク）。
3. **Cloudflare Access アプリケーション**（セルフホスト）と **Service Token** の発行。Team domain と AUD を控える。
4. **Secret の投入**: `DEVICE_AUTH_STUB_CLIENT_ID`, `DEVICE_AUTH_STUB_CLIENT_SECRET`, `ACCESS_AUD_DEVICE`（`/ws/device` 用）, `ACCESS_AUD_MCP`（`/mcp` 用）, `ACCESS_TEAM_DOMAIN`（`wrangler secret put`）。
5. **カスタムドメイン / ルート**の決定（`wrangler.toml` の `routes` はコメントアウトしたまま）。
6. **リモート MCP クライアント側の Custom Connector 設定**: Remote MCP の URL（`https://<host>/mcp`）と OAuth。クライアントが Service Token ヘッダを送れない場合、Access のポリシーをどう通すか（Access for SaaS / 別トークン方式）を先に決める。ここは未確認。
7. **Daemon の常駐**（systemd / タスクスケジューラ）。返信の主経路は Local MCP tool なので terminal handle は必須ではない。`--orca-mailbox` を設定したときだけ mailbox をポーリングするが、`orca orchestration check --terminal <handle>` は**その handle を持つ端末**でしか実行できず（agent session に束縛されたプロセスは `consumer_fenced` で拒否される）、端末を閉じると返信が失われる。常設では使わない。

## この骨格でやっていないこと

- デプロイ、リソース作成、DNS、Service Token の発行（禁止事項）。
- `server/src/durable-object.ts` は workerd で実行していない（wrangler 不在）。ロジックの正は `src/core/*` と `src/tools.ts` にあり、テストはそちらを見ている。
- リモート MCP クライアント側の OAuth / Connector の実設定。
- Daemon の実機疎通（実 Worker との WSS、Bot からの `send_message`、Windows 常駐）。`daemon/README.md` の「残作業」を参照。
