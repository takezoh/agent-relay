# V2 検証 — Cloudflare のローカル検証（2026-12-06）

対象: `docs/design/design-20261206-tech-selection.md` §5 の V2。
範囲: **ローカルのみ**。デプロイ・Cloudflare リソース作成・Service Token 発行はしていない。
検証コードは `/tmp/asr-verify/cf/`（repo の外）に置き、結果だけをこの文書に残す。

## 1. 結論

| 確かめたこと | 結果 |
|---|---|
| `@cloudflare/vitest-pool-workers` で DO + SQLite をローカル実行 | **可**。DO storage に 1 件 persist し、別呼び出しで読める。eviction 後も残る |
| WebSocket Hibernation API（`ctx.acceptWebSocket` + `serializeAttachment`） | **可**。`evictDurableObject(stub, {webSockets:"hibernate"})` で実体を落としても socket は残り、同じ client socket への次の送信で新しい DO instance の handler が動く。attachment も復元される |
| `idempotency_key` の重複排除が state に残る | **可**。`ON CONFLICT DO NOTHING` の判定を eviction 後も維持（2 回目・3 回目とも `duplicate: true`、行は 1 件） |
| `wrangler` での実 workerd 起動（`wrangler dev --local`） | **可**。アカウント・ログイン不要。プロセスを落として再起動しても DO の SQLite ファイルが `.wrangler/state/v3/do/` に残り、メッセージ・重複排除判定・WS イベント履歴が復元された |
| テスト全体の所要 | `npx vitest run` は 4 テストで **0.7 秒**（プロセス起動込み 2.2〜2.4 秒）。安定して再現 |

`vitest-pool-workers` 0.23.0 には **`evictDurableObject` がある**ため、Hibernation を「API を呼んだだけ」でなく「実体を落として再開」まで確かめられた。この点は設計時の想定（設計 §3「テスト harness が実物に近い」）を支持する。

## 2. 実行環境とバージョン

| 項目 | 値 |
|---|---|
| Node / npm | v26.14.0 / 11.21.3 |
| `wrangler`（top-level 導入） | 4.171.0 |
| `@cloudflare/vitest-pool-workers` | 0.23.0（**deprecated**。`@cloudflare/vitest-plugin` へ改称。npm 上の最新は 1.10.3） |
| `vitest` | 4.1.12（pool-workers の peer として自動導入） |
| workerd | 1.20260815.1（pool-workers 同梱の miniflare 5.20260815.0-alpha 経由）／1.20261201.1（top-level wrangler 4.171.0 経由） |
| miniflare | 5.20260815.0-alpha（pool-workers 同梱）／5.20261201.0-beta（wrangler 4.171.0 同梱） |

導入（グローバル導入はしていない）:

```sh
mkdir -p /tmp/asr-verify/cf && cd /tmp/asr-verify/cf
npm init -y
npm install --no-fund --no-audit wrangler@4 @cloudflare/vitest-pool-workers
# -> added 138 packages in 11s
```

## 3. 作ったもの（最小構成）

- `wrangler.jsonc`: `main: src/worker.ts`、`migrations: [{tag:"v1", new_sqlite_classes:["Session"]}]`、DO binding `SESSION`
- `src/worker.ts`: `Session` DO（`extends DurableObject`）
  - SQLite: `messages(seq, idem_key UNIQUE, text, ts)`、`ws_events(seq, kind, detail, ts)`。`ctx.blockConcurrencyWhile` で `CREATE TABLE IF NOT EXISTS`
  - WS: `ctx.acceptWebSocket(server)` + `server.serializeAttachment({room, joinedAt})`、`webSocketMessage` / `webSocketClose` / `webSocketError`
  - 重複排除: `INSERT ... ON CONFLICT(idem_key) DO NOTHING RETURNING seq`（返り行の有無で判定）
- `test/do.spec.ts`: 4 テスト（storage 往復、eviction 後の hibernated socket 再開、close→再接続、idempotency の eviction 越し）
- `dev-client.mjs` + `run-dev.sh`: `wrangler dev --local` を 2 回起動し、再起動越しの永続化を確認
- `vitest.config.ts`:

```ts
import { defineConfig } from "vitest/config";
import { cloudflareTest } from "@cloudflare/vitest-pool-workers";

export default defineConfig({
  plugins: [cloudflareTest({ wrangler: { configPath: "./wrangler.jsonc" } })],
});
```

## 4. 実行したコマンドと結果

### 4.1 vitest（ローカル、デプロイなし）

```sh
cd /tmp/asr-verify/cf && npx vitest run --reporter=verbose
```

```
 ✓ test/do.spec.ts > Durable Object storage (SQLite-backed) > persists one message and reads it back from a separate call 20ms
 ✓ test/do.spec.ts > WebSocket Hibernation API > accepts a connection, echoes, and resumes the same socket after eviction 13ms
 ✓ test/do.spec.ts > WebSocket Hibernation API > keeps state after an explicit close and re-connect 220ms
 ✓ test/do.spec.ts > idempotency_key deduplication > stores the first key once and reports duplicates, across an eviction 16ms

 Test Files  1 passed (1)
      Tests  4 passed (4)
   Duration  709ms
real    0m2.361s
```

各テストの中身:

1. **storage**: `POST /room/storage/message {idem_key:"k1", text:"hello"}` → `{stored:true,duplicate:false,count:1}`、`GET /room/storage/messages` で 1 件、`evictDurableObject(stub)` 後も同じ内容。
2. **hibernation 再開**: `SELF.fetch(..., {headers:{Upgrade:"websocket"}})` で 101 と `res.webSocket` を取得 → `runInDurableObject` で `state.getWebSockets().length === 1` → 送信で `{echo:"first", room, joinedAt, events:1}` → `evictDurableObject(stub, {webSockets:"hibernate"})` → 再度 `state.getWebSockets().length === 1` → **同じ client socket** から送信すると `{echo:"second", events:2}` が返り、`joinedAt` が eviction 前と一致（attachment が復元された）。event 数 2 は eviction 前の行が残っていることの確認でもある。
3. **close → 再接続**: close 後 `sockets === 0`、`evictDurableObject(stub, {webSockets:"close"})` 後に再接続して送信すると `events:3`（message / close / message の 3 件）。
4. **idempotency**: 同じ key で 3 回 POST。1 回目 `stored:true`、2 回目 `duplicate:true`、**eviction 後**の 3 回目も `duplicate:true`、行は 1 件（text は 1 回目の値）。

### 4.2 実 workerd での再起動越し永続化（`wrangler dev --local`）

```sh
cd /tmp/asr-verify/cf && ./run-dev.sh   # 起動 → 書き込み → kill → 再起動 → 読み出し
```

```
== start 1
ready after 4 polls
POST /message -> {"stored":true,"duplicate":false,"count":1}
WS echo -> {"echo":"live","room":"restart","joinedAt":1796490305377,"events":1}
== start 2 (after restart)
GET /messages -> [{"seq":1,"idem_key":"across-restart","text":"persisted"}]
GET /stats -> {"messages":1,"events":2,"sockets":0}
POST same idem_key -> {"stored":false,"duplicate":true,"count":1}
real    0m9.340s
```

DO の状態は `.wrangler/state/v3/do/asr-verify-cf-Session/<hash>.sqlite` に残る（`find .wrangler -name "*.sqlite"` で確認）。プロセス再起動は eviction と同じ結果になった。

## 5. 詰まった点（設計・実装で先に知るべきこと）

1. **パッケージが改称されている。** `@cloudflare/vitest-pool-workers@0.23.0` は deprecated で、npm 上は `@cloudflare/vitest-plugin`（1.10.3）に移っている。導入時に deprecation 警告とコードモッド案内（`npx @cloudflare/codemods vitest:pool-workers-to-vitest-plugin`）が出る。設計 §2 の「0.23.0 が存在」は事実だが、**採用時は新パッケージ名で固定する**ほうがよい。
2. **旧 API は使えない。** `@cloudflare/vitest-pool-workers/config` の `defineWorkersConfig` / `test.poolOptions.workers` は 0.23.0 の exports に無く、`Missing "./config" specifier` で即死する。新しい形は `cloudflareTest()` を Vite plugin として渡すだけ（pool は plugin 内で `configureVitest` が設定する）。`isolatedStorage` などの旧オプションも schema（`main, remoteBindings, verbose, additionalExports, miniflare, wrangler`）から消えている。
3. **config ファイルは ESM で読ませる必要がある。** `package.json` に `"type": "module"` が無いと `This package is ESM only but it was tried to load by require` で失敗する。
4. **compatibility_date の上限は同梱 workerd で決まる。** pool-workers 同梱の workerd は 1.20260815.1 なので、`compatibility_date: 2026-12-01` は `newest date supported by this server binary is "2026-08-22"` で起動失敗。**2026-08-22 に下げて通した。** top-level の `wrangler` 4.171.0 は workerd 1.20261201.1 を積むため、両者の workerd 版がずれている点に注意（テストは pool 側の workerd で走る）。
5. **`rowsWritten` は重複排除の判定に使えない。** `INSERT OR IGNORE` を噛ませても `rowsWritten` が 1 を返し、「2 回目も stored:true」になった。`ON CONFLICT DO NOTHING RETURNING seq` の返り行数で判定する形に変えて通った。実装時は「重複排除の成否は RETURNING / `changes()` で見る」を規約にする。
6. **npm 11 の install-scripts 制限。** `workerd`, `esbuild` の postinstall が `allowScripts` 未承認でスキップされたが、バイナリは `@cloudflare/workerd-linux-64` パッケージで配られるため実行に影響しなかった。CI では `npm install-scripts approve` の要否を確認する。
7. **後始末の `pkill -f` が自分のシェルを殺す。** 検証スクリプトの停止処理をパターン一致にすると、そのパターン文字列を含む自分自身のコマンドラインにも当たって 143 で落ちる。`setsid` + プロセスグループ ID を控えて `kill -TERM -$pgid` に変えて解決した（所要時間をここで数分失った）。

## 6. 所要時間

| 作業 | 時間 |
|---|---|
| npm 導入 | 11 秒 |
| Worker + DO + テスト作成 | 約 8 分 |
| 失敗の切り分け（API 改称 → ESM → compat date → rowsWritten） | 約 5 分 |
| `wrangler dev` 再起動試験の作成・実行 | 約 4 分 |
| 合計（V2） | 約 20 分 |

## 7. この検証が確かめていないこと

- **デプロイ**（`wrangler deploy`）とクラウド上の DO/SQLite/hibernation の挙動。禁止事項のため未実施。
- Cloudflare Access の Service Token / JWT 検証、OAuth 2.1 のメタデータとトークン検証（`workers-oauth-provider` の実地）。
- 本番の eviction タイミング（ローカルは `evictDurableObject` で人工的に起こした）。
- 複数 DO / シャーディング、alarm、`storage.sync()` API の挙動。
- テストの CI 実行（この環境でローカルのみ）。

## 8. 「Worker を TypeScript で作る」判断への影響

**支持する。** 設計 §3 の根拠のうち「DO SQLite・OAuth provider・harness の一次対応が揃っている（外部連携）」と「`vitest-pool-workers` で DO・WebSocket・認証を実際に動かしてテストできる（検証費）」の前者 2/3（DO SQLite・harness）が実測で裏付いた。特に、今回の設計で難しい部分である **hibernation 越しの socket 継続と重複排除の永続化**を、デプロイせず 1 秒未満のテストで回せることは、Rust/Python で同じ保証を自作する費用に対する決定的な差になる。覆す材料は出ていない。ただし採用条件として、(a) パッケージ名を `@cloudflare/vitest-plugin`（または固定した pool-workers 版）で明示し、(b) テスト用 workerd が許す compatibility_date の上限を CI で確認し、(c) 重複排除の判定を RETURNING ベースにする、の 3 点を実装規約に入れる。なお OAuth/Access の部分は未検証なので、§3 の根拠の 1/3 は依然として「公式実装がある」という資料ベースの判断のままである。
