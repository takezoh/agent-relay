# Relay Server — Cloudflare Worker + MessageRouter（TypeScript）

任意のリモート MCP クライアントから、手元の Orca の Bot へ依頼を送り、返信を受け取るための
Remote MCP 側（リレーサーバー）。Muse はそうしたクライアントの 1 つ。設計は `docs/design/design-20261206-muse-bridge.md`、言語の決定は
`docs/design/design-20261206-tech-selection.md`。

**デプロイ済み（2026-12-06、`DEVICE_AUTH = "access-jwt"`）**。Worker `agent-relay` の
新規接続先は `https://<relay-host>`。旧 `<relay-host>` は既存クライアントの移行確認まで維持する。
旧ホストでは `/ws/device` を Service Token（Access `non_identity`）、
`/mcp` を本人ログイン（Access `allow`）で保護している。新ホストでの接続前に、手順書の §7 で
Access の動作を確認する。Worker は AUD を経路ごとに検証する
（`ACCESS_AUD_DEVICE` = `/ws/device`、`ACCESS_AUD_MCP` = `/mcp`。両方必須で、欠けたら全拒否）。
Service Token はまだ発行しておらず、正しい JWT での疎通は人が実機で確かめる。
手順は `docs/operations/deploy-cloudflare-muse.md`。`wrangler deploy` は scripts に入れていない。

## 構成

```text
src/
  index.ts         fetch 入口: ルーティング → 認証 → MessageRouter DO へ委譲
  access-jwt.ts    Cloudflare Access JWT の検証（JWKS / RS256 / iss / aud / exp）
  mcp.ts           MCP Streamable HTTP の JSON-RPC（initialize / tools/list / tools/call）
  tools.ts         7 Tool の契約と実装（永続化 → 応答の順序を含む）
  durable-object.ts MessageRouter: SQLite、WS Hibernation、dispatch、alarm
  protocol.ts      Daemon ↔ Router のフレーム型とパーサ（境界の検証）
  store.ts         SQL（メッセージ・device・bot スナップショット）
  limits.ts        一覧の件数上限
  core/            純関数（テストの主対象）
    state.ts       状態遷移の定義と拒否
    messages.ts    依頼と返信のレコード、3 種の ACK、配送・失効、cursor
    idempotency.ts 引数検証、冪等キーの判定
    authorization.ts principal と可視範囲、宛先解決
    auth.ts        Device 認証（既定は拒否）
    routing.ts     HTTP ルーティング
test/              vitest（workerd 上で実行。デプロイ不要）
env.d.ts           Env の型（secret はすべて optional＝未設定でも起動して拒否する）
```

1 つの Durable Object（`MessageRouter`、DO 名 `router`）が全 device・全 message・bot スナップショットを持つ。

## Tool の契約

`tools/list` は 7 つを返す。引数はすべて `additionalProperties: false`。

| Tool | 引数 | 返すもの |
|---|---|---|
| `list_devices` | なし | `devices[]`: `device_id`, `name`, `platform`, `connected_at`, `last_seen`, `connected`, `observed_at`, `stale`, `stale_reasons`, `last_refresh_error` |
| `list_bots` | `device_id`(任意), `refresh`(任意) | `device_id`（要求された値、未指定なら null）, `bots[]`: `device_id`, `bot_id`(Orca の UUID), `name`, `specialty`, `paused`, `observed_at`, `stale`（`paused` でも配送は可能）, `devices[]`: `list_devices` と同じ形 |
| `send_message` | `bot_id`(必須), `body`(必須), `subject`, `reply_to`, `idempotency_key`, `bot_name` | `message`, `accepted: true`, `idempotent_replay` |
| `list_messages` | `direction`(任意), `unread_only`(任意), `conversation`(任意), `cursor`(任意), `bot_id`(任意), `limit`(任意) | `messages[]`（挿入順）と `next_cursor`（最後なら null） |
| `get_message` | `message_id`(必須) | `message` |
| `get_message_status` | `message_id`(必須) | `message_id`, `state`（`unknown` を含む）, `terminal`, `attempts`, `orca_message_id`, `has_reply`, `last_error`, `acks`, `updated_at`, `expires_at` |
| `acknowledge` | `message_id`(必須) | `message_id`, `read: true`（冪等） |

`message`（依頼 = `direction: "sent"`）:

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
  "acks": { "router_at": "2026-12-06T00:00:00.000Z", "daemon_at": null, "orca_at": null },
  "last_error": null,
  "created_at": "2026-12-06T00:00:00.000Z",
  "updated_at": "2026-12-06T00:00:00.000Z"
}
```

`message`（返信 = `direction: "received"`）:

```json
{
  "message_id": "msg_7f3a91c4d2e8",
  "device_id": "stub:client-id",
  "direction": "received",
  "reply_to": "msg_0123456789ab",
  "kind": "reply",
  "body": "LGTM",
  "read": false,
  "orca_message_id": "msg_5d74b9d681cb",
  "from_handle": "orca_session_id:aaa",
  "created_at": "2026-12-06T00:04:00.000Z",
  "updated_at": "2026-12-06T00:04:00.000Z"
}
```

**`reply` フィールドは無い。** 返信は `reply_to` で依頼に紐づく独立したメッセージで、
1 依頼に何通でも入る（回答・進捗・エラー）。`list_messages` の項目はもっと小さく、
`message_id` / `direction` / `reply_to` / `kind` / `body` / `created_at` / `read` だけを返す
（依頼なら `kind` と `read` は null。配送状態は `get_message_status` で読む）。

契約の正は `protocol/README.md` の「messages（依頼と返信）」。`cursor` は不透明な
base64url で、順序は挿入順（`created_at` は同じミリ秒を取りうるので位置に使わない）。
不正な `cursor` は `invalid_cursor`。

エラーは MCP の `isError: true` の結果で返る（JSON-RPC の error にはしない）。

```json
{ "error": { "code": "unknown_bot", "message": "…", "status": 404 } }
```

主なコード: `invalid_bot_id` / `empty_body` / `body_too_large` / `invalid_idempotency_key` /
`unknown_bot`(404) / `device_not_visible`(403) / `idempotency_conflict`(409) /
`message_not_found`(404) / `invalid_direction` / `invalid_unread_only` / `invalid_cursor` /
`message_not_a_request`(409) / `message_not_acknowledgeable`(409) / `storage_error`(503) /
`unknown_tool`。

### 永続化してから応答する

`send_message` は SQL に行を書いてから応答する。書けなければ `storage_error` を返し、
**受理したとは言わない**（テスト: `test/lifecycle.spec.ts` の「persist before accept」。
SQL トリガで INSERT を失敗させ、行が残らず `accepted` も返らないことを実 workerd で確認している）。

行は最初から `queued` で 1 回だけ書く。`accepted` は状態ではなく**応答の意味**である
（`accepted` で書いてから `queued` に更新する 2 回書きだと、その間で落ちた行が誰にも配送されない）。

### 冪等性

`idempotency_key` は `(device_id, key)` で一意（partial unique index）。
同じ key・同じ内容の再送は**同じ `message_id`** を `idempotent_replay: true` で返す。
同じ key で内容が違えば 409 `idempotency_conflict`。黙って上書きしない。

重複判定は `INSERT ... ON CONFLICT DO NOTHING RETURNING id` の返り行で行う。
**`rowsWritten` は使えない**（下の落とし穴 3）。

## 状態遷移と 3 つの ACK

```text
accepted ──▶ queued ──▶ dispatching ──▶ delivered ──▶ reply_received
                  │            │  ▲          │
                  │            ▼  │(retryable nack)
                  └────────────┴──┴──────────┴──▶ unknown / failed / expired
```

- `queued`: 配送対象。device が繋がっていなければ待つ（再接続で再送）
- `dispatching`: `dispatch` フレームを送った（`attempts += 1`）
- `delivered`: Daemon が `orca orchestration send` の receipt（Orca の messageId）を返した＝**Bot が持った**
  （設計 F6。Bot の処理完了ではない）
- `reply_received`: `requestId` = 送った messageId の**最初の**返信が届いた（設計 F4 / F9）。
  返信は独立したメッセージ（`direction: "received"`）で、2 通目以降はこの状態を変えない
- `unknown`: 届いたか分からない（nack `unknown_outcome`、または ACK が来ないまま試行上限）。
  自動では再送しない。`reply_received` にだけ進める
- `failed` / `expired`: 試行上限（既定 5）／期限（`expires_at`、TTL 既定 24h、alarm で判定）。
  どちらも返信だけは受ける（返信は「届いた」証拠であり、再送はしない）

`TRANSITIONS` の `reply_received` は `dispatching` / `delivered` / `unknown` / `failed` /
`expired` から入れる。`accepted` / `queued` からは入らない（配送していないので返信が来ない）。

nack は `code` で分類する（`reason` は `last_error` に残すだけ。契約は `protocol/README.md`）。

| `code` | 遷移 |
|---|---|
| `unknown_outcome` | `unknown`（再送しない） |
| `dispatch_expired` | `expired`（再送しない） |
| それ以外（`in_flight` / `bot_not_found` / `cli_start_failed` / Orca の error code …） | 試行が残っていれば `queued`、上限なら `failed` |

ACK は 3 段階を区別する（`acks.router_at` / `acks.daemon_at` / `acks.orca_at`）。

| ACK | 何を意味するか | 状態 |
|---|---|---|
| Router 受付 | DO が行を永続化した（`send_message` の応答） | `queued`（応答時点） |
| Daemon 受付 | Daemon が outbox に取った（`{"type":"ack","stage":"daemon"}`） | `dispatching` のまま |
| Orca CLI 受付 | `orca orchestration send` が messageId を返した（`stage:"orca"`） | `delivered` |

不正な遷移は `MessageTransitionError`（`illegal_transition` / `unknown_state`）で止まり、
Daemon には `{"type":"error","code":"illegal_transition"}` を返す。終端状態からは出られない。
定義の正は `src/core/state.ts` の `TRANSITIONS`。

## Daemon ↔ Worker のフレーム（契約の正は `protocol/`）

同じ表を `protocol/README.md` に置いている（schema と fixtures もそこ）。ここは
その写しで、両側の README が食い違わないようにしている。Daemon 側の型は
`daemon/internal/wire/frames.go`、Worker 側のパーサは `server/src/protocol.ts`。

| フレーム | 送信側 | 必須項目 | 意味 |
|---|---|---|---|
| `hello` | daemon → router | `type`, `protocol`, `device{client_id,name,platform,daemon_version}`, `bots[{bot_id,name}]`（`specialty` / `paused` は任意。`paused` は `list_bots` に出すだけで配送は妨げない）, `observed_at`（任意） | 接続のたびに 1 回。版と Bot snapshot、その観測時刻 |
| `ack` `stage=daemon` | daemon → router | `type`, `stage`, `message_id` | Daemon が dispatch を受け取った（CLI 実行前） |
| `ack` `stage=orca` | daemon → router | `type`, `stage`, `message_id`, `orca_message_id`（`request_id` は同じ値の重複で任意） | Orca CLI が受理し messageId を返した＝Bot が持った |
| `nack` | daemon → router | `type`, `message_id`, `reason`, `code` | この試行では届かなかった |
| `reply` | daemon → router | `type`, `request_id`, `orca_message_id`, `body`, `from_handle`, `kind`（任意、既定 `reply`） | Bot の返信（`request_id` は元メッセージの id。同じ依頼に複数通ありうる） |
| `ping` | daemon → router | `type` | router が `pong` を返す。現 Daemon は WS の制御 ping を使うため送らない |
| `welcome` | router → daemon | `type`, `protocol`, `device_id`, `queued`, `bots` | `hello` 後の受付と、待っていた件数 |
| `dispatch` | router → daemon | `type`, `protocol`, `expires_at`, `message{message_id,bot_id,bot_name,subject,body,reply_to,created_at}`, `attempt` | 1 メッセージの配送（`attempt` は 1 始まり。`expires_at` を過ぎたら daemon は新しい試行を始めない） |
| `ack_recorded` | router → daemon | `type`, `stage`, `message_id`, `state` | ack / nack を適用した結果の状態 |
| `pong` | router → daemon | `type` | `ping` への応答 |
| `error` | router → daemon | `type`, `code`, `message` | 直前のフレームを使えなかった |
| `bots_refresh` | router → daemon | `type` | Bot 一覧の再取得要求。daemon は `bots_snapshot` か `bots_refresh_failed` で答える |
| `bots_snapshot` | daemon → router | `type`, `observed_at`, `bots[{bot_id,name}]`（`specialty` / `paused` は任意） | 再取得の結果。device の snapshot を置き換える（要求が無くても受理する） |
| `bots_refresh_failed` | daemon → router | `type`, `code`, `reason` | 再取得の失敗。snapshot は残したまま、疑わしいものとして記録する |

`ack` の `stage` は必須。`daemon` = Daemon が受領（CLI 実行前）、`orca` = CLI が
受理して messageId を返した。Daemon は同一ソケットで `daemon` → `orca` の順に送る。
`stage` の無い ack は Worker が `bad_frame` で捨てる。

`hello` は接続のたびに 1 回だけ送るので、Bot の増減は Daemon が再接続したとき（と、
`list_bots(refresh: true)` に答える `bots_refresh` を受けたとき）に反映される。Daemon は接続の
たびに `orca bot list --json` を読み直し、`observed_at` にその時刻を載せる。`observed_at` の
無い `hello` は観測を主張しない（router は保存済みの一覧を残す）。`stale` の規則と待ち上限は
`protocol/README.md` の「Bot snapshot の観測時刻」「`list_bots` の `stale` と再取得」。

Device の同一性は WebSocket の tag / attachment（認証済み credential 由来）だけで
決める。フレーム内の自己申告（`hello.device`）は表示用。

## ローカルで動かす・テストする

Cloudflare のアカウントもデプロイも要らない（workerd は `@cloudflare/vitest-plugin` 同梱）。

```sh
cd server
npm install
npm test              # = vitest run（149 tests / 16 files）
npm run typecheck     # = tsc --noEmit
npm run dev           # = wrangler dev --local（ローカルのみ。デプロイしない）
```

テストは workerd 上で、Worker・Durable Object・SQLite・WebSocket Hibernation を実物のまま動かす。
カバー範囲:

| 要件 | テスト |
|---|---|
| (a) 永続化してから accepted | `test/lifecycle.spec.ts`（SQL トリガで INSERT 失敗→行なし / 応答なし） |
| (b) 冪等再送・409 | `test/lifecycle.spec.ts`、`test/core-idempotency.spec.ts` |
| (c) 状態遷移と不正遷移の拒否 | `test/core-state.spec.ts`、`test/core-messages.spec.ts`、`test/lifecycle.spec.ts`（不正 ACK） |
| (d) Hibernation 越しの再接続と state 保持 | `test/hibernation.spec.ts`（`evictDurableObject` + 同じ socket で再開） |
| (e) 認証の拒否と許可 | `test/core-auth.spec.ts`、`test/auth-jwt.spec.ts`（JWKS を騙して RS256 署名を実検証、iss/aud/exp/改竄） |
| (f) device ごとの可視範囲 | `test/visibility.spec.ts`（2 device で list_bots / list_messages / get_message / send_message） |
| MCP 管理者の可視範囲（全 device・send の宛先解決・他 device の返信） | `test/admin.spec.ts`、`test/core-authorization.spec.ts` |
| (g) 7 Tool の戻り値の形 | `test/lifecycle.spec.ts`、`test/mcp.spec.ts` |
| Remote Inbox（返信の独立メッセージ化・1 依頼 N 返信・cursor・未読・acknowledge） | `test/inbox.spec.ts` |
| (h) bot snapshot の観測時刻・`stale`・再取得 | `test/discovery.spec.ts`、`test/core-discovery.spec.ts` |
| 再送・失効（alarm） | `test/recovery.spec.ts`（nack の code 分類、ACK loss の再送、`unknown` での停止、TTL） |

### テスト用の設定

`wrangler.toml` の `[vars]` は `DEVICE_AUTH = "reject"`（既定拒否）のまま。
テストは `vitest.config.ts` の `miniflare.bindings` で `DEVICE_AUTH=stub` と
ダミーの stub client id / secret を**上書き**して動かす。実 credential はファイルに無い。
JWT 経路は `test/auth-jwt.spec.ts` がテスト内で鍵を生成し、outbound fetch を差し替えて
JWKS を返す（JWKS は本物の RSA 鍵、署名も本物）。

## 認証・認可

- `DEVICE_AUTH` の既定は **拒否**。`reject` / 未設定 / 未知の値は 401。
- `DEVICE_AUTH=stub`: `CF-Access-Client-Id` / `CF-Access-Client-Secret` を
  `DEVICE_AUTH_STUB_CLIENT_ID/SECRET` と定数時間比較。**ローカル試験専用**。
- `DEVICE_AUTH=access-jwt`: `Cf-Access-Jwt-Assertion` を実検証する。
  JWKS（`https://<team>.cloudflareaccess.com/cdn-cgi/access/certs`）を取得して RS256 署名を検証し、
  `iss` = team domain、`aud` ⊇ その経路のアプリの AUD（`/ws/device` は `ACCESS_AUD_DEVICE`、
  `/mcp` は `ACCESS_AUD_MCP`）、`exp` / `nbf`（30 秒の skew）を確認する。
  同一性は `common_name`（Service Token）→ `email` → `sub` の順で採る。
  鍵はすべて設定（`ACCESS_TEAM_DOMAIN` / `ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP`）から。差し込み用のプレースホルダは無い。
- 認証済みの principal は **自分の device だけ**を見る。`device_id` を本文で自己申告しても
  権限にはならず、引数の `device_id` が自分の device でなければ 403 `device_not_visible`。
  他 device の Bot を `bot_id` に指定しても 404 `unknown_bot`（存在を漏らさない）。
- `/mcp` には管理者権限と `list_devices` 専用の全件表示権限がある。

### MCP 管理者（`RELAY_MCP_ADMINS`）

Muse のような遠隔 MCP クライアントは daemon とは別の Service Token（= 別 device）になるため、
自分の device しか見えないと daemon の Bot に届かない。管理者に指定した principal だけ、`/mcp` で
全 device を扱える。

- `/mcp` 用 AUD で検証済みの Access JWT を、カンマ区切りの値と照合する。`email:<メール>` は
  ASCII の大文字と小文字を区別せず、`sub:<ユーザーID>` は完全一致で比較する。
  `access:<clientId>` と接頭辞なしの `<clientId>` も使える。空・未設定なら管理者なし。
- 管理者の `/mcp`:
  - `list_devices`: 全 device（`connected` / `last_seen` 付き）
  - `list_bots`: 全 device の Bot（`device_id` で絞れる）
  - `send_message`: `device_id` で任意の device へ。未指定は登録が 1 台のときだけ解決し、
    複数なら 400 `ambiguous_device`、0 台なら 400 `no_device`
  - `list_messages` / `get_message` / `get_message_status` / `acknowledge`: 全 device のメッセージ
    を `device_id` なしで参照できる。依頼 ID を `list_messages` の `conversation` に渡すと返信を絞れる。
- 管理者でない principal の挙動は変えない。`send_message` の `device_id` は今まで通り無視され、
  常に自分の device へ送る（design F10。引数で credential の device は変わらない）。
- `/ws/device` は `RELAY_MCP_ADMINS` を一切見ない（daemon が自分の権限を広げる経路を作らない）。

## 環境変数・secret

`wrangler.toml` の `[vars]`（secret ではない）:

| 名前 | 既定 | 意味 |
|---|---|---|
| `DEVICE_AUTH` | `reject` | `access-jwt` / `stub` / それ以外は拒否 |
| `RELAY_TTL_SECONDS` | `86400` | `expired` にするまでの時間 |
| `RELAY_MAX_ATTEMPTS` | `5` | NACK / ACK loss を `failed`（ACK loss は `unknown`）にする試行回数 |
| `RELAY_ACK_TIMEOUT_SECONDS` | `300` | ack が来ない `dispatching` を `queued` に戻すまでの時間（daemon の send timeout より長く） |
| `RELAY_DISPATCH_BATCH` | `20` | 1 回の配送で送る件数 |
| `RELAY_BOTS_STALE_SECONDS` | `900` | bot snapshot を `stale` と呼ぶまでの経過時間（`observed_at` からの秒） |
| `RELAY_BOTS_REFRESH_TIMEOUT_SECONDS` | `5` | `list_bots(refresh: true)` が再取得の答えを待つ上限（秒）。遅れて届いた答えも保存する |

`wrangler secret put` で設定する binding。

| 名前 | 用途 |
|---|---|
| `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP` | Access JWT の検証 |
| `DEVICE_AUTH_STUB_CLIENT_ID`, `DEVICE_AUTH_STUB_CLIENT_SECRET` | `stub` 認証でのみ使う資格情報 |
| `RELAY_MCP_ADMINS` | `/mcp` で全 device を扱える Access JWT のカンマ区切り allowlist。空・未設定なら管理者なし |
| `RELAY_MCP_LIST_DEVICES_CLIENT_ID` | 検証済み Access JWT が設定と一致する場合に `list_devices` の全件表示だけを許可する。ID の確認手順は [Muse の運用手順](../docs/operations/deploy-cloudflare-muse.md#441-muse-で全登録端末を表示する)を参照 |

AUD は経路ごとに分ける（`/ws/device` は Service Token 用アプリ、`/mcp` は本人ログイン用アプリ）。

## デプロイ前に人がやること

1. **Cloudflare アカウント・プランの決定**（DO は SQLite クラス。無料枠/課金を確認）。
   アカウント ID はリポジトリに書かない（`wrangler.toml` の `account_id` はコメントのまま）。
2. **Cloudflare Access アプリケーション**（セルフホスト）を作り、**AUD** と **team domain** を控える。
3. **Service Token の発行**（Daemon 用）。client id / secret は OS の資格情報域へ。
   `common_name` が device の同一性になるので、**device ごとに別の Service Token** を発行する。
4. **secret の投入**: `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP`（`wrangler secret put`）。
5. **`DEVICE_AUTH` を `access-jwt` に変更**（`wrangler.toml` の `[vars]`）。`stub` のまま出さない。
6. **workers.dev を無効にする**（`wrangler.toml` の `workers_dev = false` を維持する）。
   `*.workers.dev` は Access を通らない公開経路になるため、デプロイ後に
   `wrangler deployments list` / ダッシュボードで workers.dev の URL が無いことを確認する。
   有効なままだと、Service Token も Access JWT も要らない入口が 1 つ増える。
7. **カスタムドメイン / ルート**の決定（`routes` はコメントアウトしたまま）。
8. **Durable Object の migration**（`v1` / `new_sqlite_classes`）は初回 deploy が適用する。
   既に別名で作っていた場合は tag を変える（同じ tag の再適用はできない）。
9. **リモート MCP クライアント側の Custom Connector**: Remote MCP の URL（`https://<host>/mcp`）と OAuth。
   クライアントが Access を通れるか（Service Token ヘッダを送れるか、OAuth 2.1 + 動的クライアント登録を使えるか）は
   **未検証**（設計 V3）。ここが決まるまで本番公開しない。
10. **Daemon の常駐**（systemd / タスクスケジューラ）と、Daemon が名乗る Orca terminal handle の用意。
   `orca orchestration check --terminal <handle>` は**その handle を持つ端末**でしか実行できない
   （agent session に束縛されたプロセスは `consumer_fencing` で拒否される）。

## 落とし穴（実測）

1. **`compatibility_date` の上限は同梱 workerd が決める。** `@cloudflare/vitest-plugin` 同梱の
   workerd は `2026-08-22` が上限（`2026-12-01` は `newest date supported by this server binary is
   "2026-08-22"` で起動失敗）。top-level `wrangler` の workerd はもっと新しいので、
   `wrangler dev` だけ通って `npm test` が落ちる、というずれ方をする。
2. **`@cloudflare/vitest-pool-workers` は `@cloudflare/vitest-plugin` に改称**（0.23.0 は deprecated）。
   旧 `defineWorkersConfig` / `test.poolOptions.workers` / `isolatedStorage` は無い。
   新しい形は `cloudflareTest()` を Vite plugin として渡すだけ。
3. **`rowsWritten` は重複排除の判定に使えない。** `INSERT OR IGNORE` でも 1 を返す。
   `ON CONFLICT DO NOTHING RETURNING id` の返り行で判定する。
4. **1.10.3 には `fetchMock` が無い**（`cloudflare:test` の export に無い）。テストでは
   `globalThis.fetch` を差し替えて JWKS を返している（Worker はテストと同じ isolate で動く）。
5. **per-test の storage 分離も無い。** 統合テストは `beforeEach` で `reset()` し、
   `vitest.config.ts` で `fileParallelism: false` にしている（router は 1 つの DO なので、
   並列に reset すると互いのテストを壊す）。
6. **npm 11 の install-scripts 制限**: `workerd` / `esbuild` の postinstall が未承認でも、
   バイナリは `@cloudflare/workerd-linux-64` で配られるためテストは動く。
7. **`deactivate()` を忘れた `fetchMock` 相当の差し替えはテストを汚す。** 上の 4 の方法では
   `afterEach` で必ず元の `fetch` に戻す。
8. **entry module の named export は handler とみなされる。** `src/index.ts` が `VERSION` /
   `MAX_MCP_BODY_BYTES` / `ROUTER_NAME` のような値を named export していると、
   `wrangler dev --local` は `Incorrect type for map entry '…': the provided value is not of type
   'function or ExportedHandler'` で起動しない（vitest は default handler しか import しないので
   気付かない）。entry からは handler と Durable Object クラスだけを export し、値はモジュール内の
   `const` に置く。
9. **`bots` / `messages` テーブルの形を変えたらローカルの SQL 状態は作り直す。** `seen_at` を
   `devices.bots_observed_at`（snapshot 単位）へ移したときと、`messages` を
   「依頼と返信の 2 方向 + `read`」に作り直したとき（Step 8 batch 2b）が該当する。
   `wrangler dev --local` の既存状態は `CREATE TABLE IF NOT EXISTS` では移行されない
   （未デプロイなので migration は持たない。`.wrangler/state` を消して作り直す）。

## 設計書からの逸脱と理由

1. **DO は device ごとではなく 1 つの `MessageRouter`。** 試作は「1 Device = 1 DO」だったが、
   `list_devices` と Daemon 接続の管理は device 横断の関心事で、認可の境界を 1 箇所に置けるほうが
   検証しやすい。device の分離は全クエリの `device_id` と socket の tag で担保する。
2. **`send_message` は `queued` で 1 回だけ書く**（`accepted` は応答の意味）。上で述べた二重書きの
   クラッシュ窓を無くすため。状態機械としては `accepted → queued` を保持し、単体テストで固定している。
3. **Streamable HTTP は JSON 応答のみ**（SSE のストリームも `GET /mcp` も開かない。GET は 405）。
   接続するクライアントが SSE を要求するかは未確認で、確認できたら足す。
4. **`list_devices` は認証済み principal 自身の device だけ**を返す。複数 device を 1 アカウントで
   束ねる可視範囲（リモート principal のアカウントモデル）は未決なので、決まっていない権限を作らない。
   `src/core/authorization.ts` の `visibleDeviceIds` が唯一の変更点になる。
5. **Access の user トークンも受ける**（`email` / `sub` を同一性にする）。クライアントの接続方式
   （Service Token か OAuth か）が未決のため、Service Token だけに閉じていない。本番で使う方式が
   決まったら絞る。

## この実装でやっていないこと

- デプロイ、Cloudflare リソースの作成、DNS、Service Token 発行。
- OAuth 2.1 のメタデータ・動的クライアント登録（`workers-oauth-provider`）— クライアント側の前提が未確認。
- SSE / サーバ主導の通知（wake-up）。
- アカウント横断の可視範囲、複数 device の束ね方。
- Bot からの自発通知（`reply_to` の無い送信）。返信は常に既存の依頼に紐づくので、
  Inbox に入るのは依頼への返信だけ（`protocol/README.md` に未対応と明記）。
- `wrangler dev --local` を落として再起動する越しの永続化確認（DO の SQL は
  `evictDurableObject` と `reset()` で検証済み。プロセス再起動は V2 の検証記録を参照）。
- ACK が来ないまま socket が落ちた `dispatching` の回収は alarm で行う（`RELAY_ACK_TIMEOUT_SECONDS`
  を過ぎたら `queued` に戻して再送し、`RELAY_MAX_ATTEMPTS` で `unknown` にする）。実 Worker で
  socket を落として確かめるのは未実施（テストは alarm を直接叩いている）。
- CI（この環境ではローカルのみ）。
