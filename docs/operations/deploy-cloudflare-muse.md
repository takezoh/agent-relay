# Agent Relay を Cloudflare へ出す手順（2026-12-06 版、2 まで実施済み）

**2026-12-06 時点の状態**: 2（デプロイ）と 3（ルート）まで実施済み。Worker `agent-relay` は
Version ID `2e99a830-78b2-4ef3-ae79-851d4fc67374` で動いており、`https://<relay-host>/healthz` は `ok` を返す。
**Access アプリと Service Token はまだ無い**ので、`DEVICE_AUTH = "reject"` のままで device 要求はすべて 401。
`server/wrangler.toml` は `workers_dev = false`、`DEVICE_AUTH = "reject"`（既定で全拒否）なので、何も設定しないままデプロイしても device 要求は通らない。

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

## 4. Access アプリ（2 つの入口を分ける）
1. **device 用**: `<relay-host>/ws/device` に Service Token を要求するポリシー（`Service Auth`、対象は device ごとの Service Token）。
2. **MCP 用**: `<relay-host>/mcp` は OAuth（Access のアプリ + 許可ポリシー）。Muse の Custom Connector はここに繋ぐ。
3. Access アプリから **AUD タグ**を控え、Worker の secret に入れる:
```sh
npx wrangler secret put ACCESS_AUD        # AUD タグ
npx wrangler secret put ACCESS_TEAM_DOMAIN # <team>.cloudflareaccess.com
```
4. `wrangler.toml` の `DEVICE_AUTH` を `"access-jwt"` に変えて再デプロイ:
```sh
npx wrangler deploy
```
`DEVICE_AUTH` が `"reject"` のままだと全 device 要求が 401 で落ちる（fail closed の設計）。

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
| 段 | コマンド | 期待 |
|---|---|---|
| Worker 起動 | `curl -s https://<relay-host>/healthz` | `ok` |
| Access（MCP） | ブラウザで `https://<relay-host>/mcp` を開く | Access のログインに飛ぶ（= 保護されている） |
| device 認証 | `relayd doctor` | `device auth ok` |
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
