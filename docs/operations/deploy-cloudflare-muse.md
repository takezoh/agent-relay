# Agent Relay を Cloudflare へ出す手順（2026-12-06 版、4 まで実施済み）

**2026-12-06 時点の状態**: 1〜4 まで実施済み。Worker `agent-relay` は Version ID
`9ad50633-7f6a-49f0-a666-06ca8df48f3f` で動き、`DEVICE_AUTH = "access-jwt"`、`ACCESS_AUD` /
`ACCESS_TEAM_DOMAIN` は secret として投入済み。`https://<relay-host>/healthz` は 200、
`/mcp` と `/ws/device` は Access の背後にあり、JWT 無しでは到達できない。
**Service Token はまだ発行していない**（人が発行する）。

**既知の制約（実装側・未修正）**: Worker は `ACCESS_AUD` 1 つだけを検証し、`/mcp` も `/ws/device` と
同じ device 認証を通る。Access アプリを 2 つに分けたため AUD も 2 つあり、現状 `ACCESS_AUD` には
**device 用アプリ**の AUD を入れてあるので、`/mcp` のユーザ JWT（aud = MCP 用アプリ AUD）は
Worker に届いても `wrong_audience` で 403 になる。解消案は §4.4。

## 0. 必要なもの（人の判断）
| 項目 | 例 | 備考 |
|---|---|---|
| Cloudflare アカウント | **デフォルトアカウント**（2026-12-06 決定） | Workers 有料/無料は DO の SQLite と Hibernation が使える範囲で選ぶ |
| ホスト名 | **`<relay-host>`**（2026-12-06 決定。`<zone>` のサブドメイン） | `workers.dev` は**使わない**（Access を迂回できるため `workers_dev = false`） |
| Access のセルフホストアプリ | `<relay-host>` | device（daemon）は **Service Token**、Muse などの MCP クライアントは **OAuth** |
| Service Token | device ごとに 1 つ | `CF-Access-Client-Id` / `CF-Access-Client-Secret`。OS の資格情報域に置く |
| `ACCESS_AUD` | Access アプリの AUD タグ | Worker が JWT の aud を検証する |

## 1. 認証（デプロイする端末で 1 回）
```sh
cd server
npx wrangler login          # ブラウザで Cloudflare にサインイン
npx wrangler whoami         # アカウント ID を控える
```
CI などブラウザが使えない場合のみ `CLOUDFLARE_API_TOKEN`（Workers Scripts:Edit、Zone:Read、Access:Edit 相当）を使う。トークンは chat やファイルに残さない。

## 2. デプロイ（DO の migration つき）— 実施済み
```sh
cd server
npx wrangler deploy
```
- `[[migrations]] tag = "v1" / new_sqlite_classes = ["MessageRouter"]` が適用され、
  DO 名前空間 `agent-relay_MessageRouter`（`use_sqlite: true`）ができた。
- `workers_dev = false` なので公開 URL はできない（`routes` で custom domain を付ける）。

## 3. ルートと DNS — 設定済み
`server/wrangler.toml` に次を入れてあるので、デプロイだけで custom domain と DNS レコードが作られる
（2026-12-06 のデプロイで `<relay-host> (custom domain)` が付いた）。ダッシュボード操作も
`npx wrangler routes list` も不要。

```toml
routes = [{ pattern = "<relay-host>", custom_domain = true }]
```

## 4. Access アプリ（2 つの入口を分ける）— 作成済み（Service Token は未発行）

2 つの self_hosted アプリを作り、`/ws/device` は Service Token、`/mcp` は本人のログインに分けた。
AUD タグは秘密ではない（Access のログイン URL に `kid` として現れる）。

| 用途 | アプリ名 | ドメイン | アプリ ID | AUD | ポリシー |
|---|---|---|---|---|---|
| device（daemon） | `agent-relay device` | `<relay-host>/ws/device` | `<app-id>` | `<audience>` | `Device service tokens`（`non_identity`、include `any_valid_service_token`） |
| MCP（Muse など） | `agent-relay mcp` | `<relay-host>/mcp` | `<app-id>` | `<audience>` | `Owner only`（`allow`、include `email: <owner-email>`） |

team domain: `<team>.cloudflareaccess.com`。

## 4.1 secret の投入（実施済み）
`ACCESS_AUD` と `ACCESS_TEAM_DOMAIN` を `wrangler secret put` で入れた（値は表示していない）。
```sh
cd server
jq -r .aud path/to/app.json | npx wrangler secret put ACCESS_AUD
printf '%s' '<team>.cloudflareaccess.com' | npx wrangler secret put ACCESS_TEAM_DOMAIN
npx wrangler secret list   # ACCESS_AUD / ACCESS_TEAM_DOMAIN の 2 つがあればよい
```

## 4.2 `ACCESS_AUD` にどちらの AUD を入れるか（現時点の判断）
`server/src/index.ts` は `/healthz` 以外のすべての経路を `authenticateDevice` に通し、
`server/src/access-jwt.ts` の `validateAccessClaims` は `ACCESS_AUD` を含むかだけを許す（単一 aud）。
つまり **2 つのアプリを分けたままでは、片方の入口しか Worker を通れない**。
`DEVICE_AUTH=access-jwt` は daemon（Service Token）のための設定で、identity も service token の
`common_name` 前提なので、`ACCESS_AUD` には device 用アプリの AUD を入れてある。

## 4.3 `DEVICE_AUTH` の切り替えと再デプロイ（実施済み）
`server/wrangler.toml` の `DEVICE_AUTH` を `"access-jwt"` に変えて `npx wrangler deploy` した
（Version ID `9ad50633-7f6a-49f0-a666-06ca8df48f3f`）。

## 4.4 残っている設計判断（未修正。人が選ぶ）
`/mcp` を現在のコードで通すには、次のどちらかが要る。
1. **Access アプリを 1 つに統合する**（コード変更なし）: `<relay-host>` 全体を 1 アプリにし、
   ポリシーを 2 つ（`allow` email と `non_identity` `any_valid_service_token`）持たせる。AUD が 1 つになる。
2. **AUD を経路ごとに持つ**（実装変更）: `src/access-jwt.ts` の検証に audience の配列を許し、
   `ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP` のように secret を 2 つに分けて `index.ts` で経路ごとに選ぶ。

## 5. daemon 側（Windows）
```powershell
relayd.exe run `
  --ws-url wss://<relay-host>/ws/device `
  --orca-exe C:\path\to\orca.exe
```
- Service Token は環境変数ではなく **OS の資格情報域**（DPAPI / 資格情報マネージャ）に置く実装が未着手。当面は環境変数で動かし、常駐化のときに移す。
- 常駐化（タスクスケジューラ or サービス）と `--orca-from` の terminal handle の用意は未実装。

## 6. Muse 側
1. Muse の Custom Connector に `https://<relay-host>/mcp` を登録し、OAuth で認可する。
2. `initialize` → `tools/list` → `list_bots` → `send_message` → `list_messages` の順に試す。
3. Muse が OAuth 2.1 の動的クライアント登録に対応しているかは**未確認**。Access のアプリ設定（OAuth クライアント種別）は Muse の対応に合わせて決める。

## 7. 疎通の確認（順に）

2026-12-06 にブラウザ無しで確かめた結果（Access 有効化後、Version ID `9ad50633`）:

| 確認 | コマンド | 実測 |
|---|---|---|
| Worker 起動 | `curl -s https://<relay-host>/healthz` | 200 `{"ok":true,...,"deviceAuth":"access-jwt"}` |
| Access（MCP） | `curl -i -X POST https://<relay-host>/mcp`（JWT 無し） | 302 → `https://<team>.cloudflareaccess.com/cdn-cgi/access/login/<relay-host>?...&kid=1eb04c35…`（MCP 用アプリのログイン画面へ） |
| Access（MCP） | `curl -i https://<relay-host>/mcp` | 同じ 302（ブラウザで開いてもログインに飛ぶ） |
| device 認証 | `curl -i https://<relay-host>/ws/device`（Service Token 無し。Upgrade 付きも同じ） | 403（Cloudflare Access のエラーペ－ジ。ログイン導線なし） |
| 偽 JWT（MCP） | `curl -i -X POST …/mcp -H 'Cf-Access-Jwt-Assertion: <偽>'` | 302（Access が再ログインへ） |
| 偽 JWT（device） | `curl -i …/ws/device -H 'Cf-Access-Jwt-Assertion: <偽>'` | 403 |
| 偽 Service Token | `curl -i -X POST …/mcp -H 'CF-Access-Client-Id: x' -H 'CF-Access-Client-Secret: y'` | 401 |

以下は人が実機で行う残りの確認:

| 段 | コマンド | 期待 |
|---|---|---|
| device 認証 | `relayd doctor` | `device auth ok`（Service Token 発行後） |
| WS | `relayd run` のログ | 接続と heartbeat |
| 配送 | MCP から `send_message` | `accepted`、daemon が実 Orca に配送 |
| 返信 | `list_messages` | `reply_received` / `has_reply: true` |

## 8. 戻し方
- `npx wrangler rollback` で前のバージョンへ。DO のデータは残る（消すなら `wrangler delete` の前にエクスポート）。
- Access アプリと Service Token を消す → device は繋がらなくなる（その前に daemon を止める）。
- `workers_dev` は常に `false` のまま（公開経路を作らない）。

## 9. この VM からデプロイする場合（API トークン）

この sandbox の `wrangler` は未ログインなので、次のどちらかが要る。**トークンは chat に貼らない。**

1. **ホストで流す（推奨）**: ホストで `npx wrangler login` してから、この文書の 2 以降を実行する。VPS もブラウザもホスト側で完結する。
2. **この VM から流す**: Cloudflare の API トークンを作り（スコープは下記）、**0600 のファイル**としてこの VM に置く。置き場所は `/home/agent/.cf-agent-relay.token`。読み込みは
   ```sh
   cd server && CLOUDFLARE_API_TOKEN="$(cat /home/agent/.cf-agent-relay.token)" npx wrangler whoami
   ```
   使い終わったらトークンを revoke し、ファイルを消す。

必要なスコープ（最小）:
- Account: **Workers Scripts:Edit**
- Zone `<zone>`: **Zone:Read**、**DNS:Edit**、**Access: Apps and Policies:Edit**
（`workers_dev=false` のため、公開経路の作成権限は要らない）
