# Agent Relay を Cloudflare へ出す手順（2026-12-06 版、4 まで実施済み）

**2026-12-06 時点の状態**: 1〜4 まで実施済み。Worker `agent-relay` は Version ID
`<version-id>` で動き、`DEVICE_AUTH = "access-jwt"`、
`ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP` / `ACCESS_TEAM_DOMAIN` は secret として投入済み。
`https://<relay-host>/healthz` は 200、`/mcp` と `/ws/device` は Access の背後にあり、
JWT 無しでは到達できない。**Service Token はまだ発行していない**（人が発行する）。

**AUD は経路ごとに検証する**: `/ws/device` は device 用アプリの AUD、`/mcp` は MCP 用アプリの AUD。
片方の AUD で両方を通すと、service token 保持者が `/mcp` に入れる（またはその逆）ので境界が崩れる。

**MCP 管理者（`RELAY_MCP_ADMINS`）**: 遠隔 MCP クライアントは daemon とは別 device になるため、
そこから daemon の Bot に届けるには管理者指定が要る。権限の範囲は §4.4 を参照。
Muse で全登録端末の一覧だけを表示する場合は §4.4.1 を参照。

## 0. 必要なもの（人の判断）
| 項目 | 例 | 備考 |
|---|---|---|
| Cloudflare アカウント | **デフォルトアカウント**（2026-12-06 決定） | Workers 有料/無料は DO の SQLite と Hibernation が使える範囲で選ぶ |
| ホスト名 | 新規接続は **`<relay-host>`** | `workers.dev` は**使わない**（Access を迂回できるため `workers_dev = false`） |
| Access のセルフホストアプリ | device 用と MCP 用に分ける（§4） | device（daemon）は **Service Token**、Muse などの MCP クライアントは **OAuth** |
| Service Token | device ごとに 1 つ | `CF-Access-Client-Id` / `CF-Access-Client-Secret`。OS の資格情報域に置く |
| `ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP` | 各 Access アプリの AUD タグ | Worker が経路ごとに JWT の aud を検証する（両方必須） |
| `RELAY_MCP_ADMINS` | MCP クライアントの principal | `/mcp` で全 device を扱える相手。空なら管理者なし |
| `RELAY_MCP_LIST_DEVICES_CLIENT_ID` | 確認済みの Access 識別子（カンマ区切り） | `list_devices` だけで全登録端末を表示。未設定または空なら追加権限なし |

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
既存 Worker の custom domain に `<relay-host>` を追加した。新規接続にはこのホスト名を使う。
`<relay-host>` は既存クライアントの移行確認まで維持する。

```toml
routes = [
  { pattern = "<relay-host>", custom_domain = true },
  { pattern = "<relay-host>", custom_domain = true },
]
```

## 4. Access アプリ（2 つの入口を分ける）— 作成済み（Service Token は未発行）

2 つの self_hosted アプリを作り、`/ws/device` は Service Token、`/mcp` は本人のログインに分けた。
AUD タグは秘密ではない（Access のログイン URL に `kid` として現れる）。
以下は旧ホストで作成したときの記録。新ホストで接続を始める前に §7 の確認を行う。

| 用途 | アプリ名 | ドメイン | アプリ ID | AUD | ポリシー |
|---|---|---|---|---|---|
| device（daemon） | `agent-relay device` | `<relay-host>/ws/device` | `<app-id>` | `<audience>` | `Device service tokens`（`non_identity`、include `any_valid_service_token`） |
| MCP（Muse など） | `agent-relay mcp` | `<relay-host>/mcp` | `<app-id>` | `<audience>` | `Owner only`（`allow`、include `email: <owner-email>`） |

team domain: `<team>.cloudflareaccess.com`。

## 4.1 secret の投入（実施済み）
`ACCESS_AUD_DEVICE`（device 用アプリ）、`ACCESS_AUD_MCP`（MCP 用アプリ）、`ACCESS_TEAM_DOMAIN`
の 3 つを `wrangler secret put` で入れた（値は表示していない。古い `ACCESS_AUD` は削除済み）。
```sh
cd server
jq -r .aud path/to/device-app.json | npx wrangler secret put ACCESS_AUD_DEVICE
jq -r .aud path/to/mcp-app.json    | npx wrangler secret put ACCESS_AUD_MCP
printf '%s' '<team>.cloudflareaccess.com' | npx wrangler secret put ACCESS_TEAM_DOMAIN
npx wrangler secret list   # 上の 3 つがあればよい（ACCESS_AUD は残さない）
```

## 4.2 AUD は経路ごとに検証する（実装済み）
- `server/src/core/auth.ts` の `accessConfigFromEnv` が `ACCESS_TEAM_DOMAIN` / `ACCESS_AUD_DEVICE` /
  `ACCESS_AUD_MCP` を読み、**どれか 1 つでも欠けたら検証器を作らない**（= 全経路 401、fail closed）。
  片方だけ設定された中途半端なデプロイで、無防備な経路が生まれないようにするため。
- `server/src/index.ts` が経路で使い分ける: `/ws/device` → `ACCESS_AUD_DEVICE`、`/mcp` → `ACCESS_AUD_MCP`。
  `/healthz` は Access の対象外（認証不要）。
- `src/access-jwt.ts` の検証自体（JWKS、iss、aud、exp、kid ローテーション）は変えていない。
- テスト: `test/auth-jwt.spec.ts` の「checks each path against its own application AUD」で
  `/ws/device` + device AUD は 426（認証は通過、upgrade 不足）、`/ws/device` + MCP AUD は 403、
  `/mcp` + MCP AUD は 200、`/mcp` + device AUD は 403、未設定はどちらの経路も 401 を確認している。

## 4.3 `DEVICE_AUTH` の切り替えと再デプロイ（実施済み）
`server/wrangler.toml` の `DEVICE_AUTH` を `"access-jwt"` にした上で `npx wrangler deploy`。
最新は Version ID `<version-id>`（AUD 分割版）。

## 4.4 MCP 管理者（`RELAY_MCP_ADMINS`）

遠隔 MCP クライアント（Muse など）は daemon とは別の Service Token = 別 device になる。Phase 1 の
可視範囲は自分の device だけなので、そのままでは daemon の Bot に届かない。管理者に指定した
principal だけ `/mcp` で全 device を扱える。

- Muse の本人を許可する場合は、確認済みの `email:<メール>,sub:<ユーザーID>` を
  `RELAY_MCP_ADMINS` の secret に設定する。Worker は `/mcp` 用 AUD で検証した Access JWT の
  `email` を ASCII の大文字小文字を区別せず、`sub` を完全一致で照合する。
  `access:<clientId>` と接頭辞なしの `<clientId>` も使える。空・未設定なら管理者なし。
- 管理者の `/mcp`: `list_devices` は全 device、`list_bots` は全 device の Bot（`device_id` で絞れる）、
  `send_message` は `device_id` で任意の device へ（未指定は登録 1 台のときだけ。複数なら 400
  `ambiguous_device`、0 台なら 400 `no_device`）。`list_messages` / `get_message` /
  `get_message_status` / `acknowledge` も全 device のメッセージを見る（返信を読むために必要）。
- 管理者でない principal は今まで通り自分の device だけ。`send_message` の `device_id` は無視される。
- `/ws/device` は `RELAY_MCP_ADMINS` を見ない（daemon が自分の権限を広げる経路を作らない）。

2026-12-06 の実環境確認（管理者あり: Version ID `0ca688f4-9bc9-4050-82e5-326959848c7f`）:

| 確認 | 結果 |
|---|---|
| `initialize` / `tools/list`（テスト用 Service Token で `/mcp`） | 200（`protocolVersion 2025-06-18`、7 Tool） |
| `list_bots` に他 device の `device_id` | 200・空（管理者でないと同じ呼び出しは 403 `device_not_visible`） |
| `send_message` を `device_id` 無しで | 400 `no_device`（登録 device が 0 台のため） |
| `list_devices` | 空。daemon の device 行が無い = `hello` 未完了（`relayd run` が未接続） |

daemon が接続していないため、`list_bots` で Developer を引く段から先（送信・返信）は未実施。
管理者を外した状態（Version ID `<version-id>`、`RELAY_MCP_ADMINS = ""`）で
同じ呼び出しが 403 に戻ることは確認済み。

2026-12-06 08:05〜08:10 に、所有者が `relayd run` を起動したとの連絡を受けて再試行した
（管理者あり: Version ID `ccc63d81-c085-48d2-9efd-259a2b2ed20f`）。結果は同じく `list_devices` が空で、
この VM には relayd プロセスも外向き 443 の接続も無かった。`/ws/device` に有効な Service Token で
Upgrade を投げると **426 `upgrade_required`**（= Access と Worker の認証は通り、upgrade ヘッダが
プロキシで落ちただけ）が返るので、受け口側の設定は生きている。daemon 側の接続（トークンの受け渡し、
`--url`、ハンドシェイクの失敗）を確認する必要がある。最終状態は `RELAY_MCP_ADMINS = ""`、
Version ID `7f29ed3b-5e60-4e19-9594-74fcbb435eee`、テスト用 Service Token は削除済み。

2026-12-06 10:03 の再試行（daemon を Windows host で `relayd doctor` → `run`、管理者あり:
Version ID `20b230e1-8749-45b8-a54c-90c47b0b30c3`）で **device は見えるようになった**:
`access:353db92d…access` / name `DESKTOP-PJNFA6R` / `windows/amd64` / `connected: true`。
ただし `list_bots(refresh: true)` の再読が
`bot_list_failed: exec: "orca": executable file not found in %PATH%` で失敗し、Bot 一覧は空のまま
（`observed_at: null`、stale_reasons `never_observed` / `refresh_failed`）。daemon が `orca` CLI を
解決できないのが原因なので、`relayd run --orca <orca のパス>` か PATH の設定が要る。
`send_message` は `unknown_bot`（snapshot が無いので宛先が引けない）。
`/ws/device` に有効な Service Token で Upgrade すると 426 `upgrade_required`（認証は通過）。
最終状態は `RELAY_MCP_ADMINS = ""`、Version ID `6bee720d-488a-482f-b72c-e1999c4ba5be`、
テスト用 Service Token は削除済み。

2026-12-06 10:27〜10:33 の再試行（`doctor` 全 ok、orca CLI 1.4.286、bot list 6 の Windows host。
管理者あり: Version ID `e2ba1cd2-5a4d-4870-9186-6a2e7b92780c`）: `list_devices` を 10 秒間隔で
約 5 分ポーリングしたが、device `DESKTOP-PJNFA6R` は `connected: false` のままだった
（`last_seen` 10:26:43、`observed_at` 10:26:22、`stale_reasons: ["offline"]`）。保存済み snapshot には
6 bots（Developer `c915bfa1-…` を含む）が入っており、`/ws/device` に有効な Service Token で Upgrade
すると 426 `upgrade_required`（認証は通過）。つまり受け口と snapshot は正常で、`relayd run` の
WS が維持されていない（送信中または再接続待ち）。最終状態は `RELAY_MCP_ADMINS = ""`、
Version ID `5d3f2820-6dfa-4cd2-85c1-5f841dca4a7a`、テスト用 Service Token は削除済み。

2026-12-06 10:42 の再試行（daemon が常駐で接続、管理者あり: Version ID
`a3285630-6b62-48a1-8be2-640cd526db2e`）で **relay から daemon まで届いた**:
`list_devices` は `DESKTOP-PJNFA6R` を `connected: true` / `stale: false`（`observed_at` 10:40:32）で返し、
`list_bots` は 6 bots（Developer `c915bfa1-…` を含む）、`send_message` は `accepted: true`
（`msg_b15a7bde267c`、10:42:16）で daemon 段の ack（`daemon_at` 10:42:16.354）まで記録された。
その後の `get_message_status` は `state: queued` / `attempts: 2` / `has_reply: false` で、
`last_error` は
`orca send refused: code=no_active_sender_terminal: Could not determine the calling terminal for this
orchestration command. Pass --from with your own terminal's handle …`。daemon が Orca の terminal
handle を持たない（`AGENT_RELAY_ORCA_FROM` / `--orca-from` 未設定で、生きた Orca terminal の中で
動いていない）ため **daemon → Orca の送信段で止まる**。`list_messages`（受信箱）は空。
同じ設定が返信のポーリングにも必要なので、`--orca-from` を渡す（または live terminal 内で起動する）
まで配送は完了しない。relay・Access・AUD・snapshot の側は正常。
最終状態は `RELAY_MCP_ADMINS = ""`、Version ID `da4e2afb-6e42-46f3-9b35-cab75bea9592`、
テスト用 Service Token は削除済み。

2026-12-06 10:53 の再試行（daemon に `AGENT_RELAY_ORCA_FROM=term_4f0c2c39-…` を設定。管理者あり:
Version ID `1ffa3d3c-a1c7-490a-bd64-a36e36608cd5`）: `list_devices` は `connected: true` /
`stale: false`、`list_bots` は 6 bots、`send_message` は `accepted: true`（`msg_01d44e1b9ab6`、
10:53:21）で daemon 段の ack（`daemon_at` 10:55:32）まで記録されたが、配送は
`orca send refused: code=runtime_error: There is no bot named c915bfa1-… on this computer. Developer is
on orca.sbx: use --on orca.sbx --to bot:Developer.` で止まった。3 分超ポーリングしても
`state: queued` / `attempts: 2` / `has_reply: false`、受信箱は空。
原因は adapter の `orca orchestration send` が `--to bot:<uuid>` だけを渡し、Bot が別の Orca
ホスト（`orca.sbx`）に居る場合に必要な `--on <host>` を付けていないこと。`--orca-from` の
問題（前回の `no_active_sender_terminal`）は解消しており、次の段で止まっている。
最終状態は `RELAY_MCP_ADMINS = ""`、Version ID `fd252121-441f-4364-9e76-a8d9bb983a2c`、
テスト用 Service Token は削除済み。

2026-12-06 11:00 の再試行（`--on` 対応を実装後。管理者あり: Version ID
`d73d3fab-ac90-4bfd-b87f-919de931a00f`）: relay → daemon は通る（`msg_326a38a4a30d` accepted、
`daemon_at` 11:00:31）が、**動いている daemon は `--on` 対応前のバイナリ**なので同じ
`There is no bot named … on this computer … use --on orca.sbx` で止まった。実装（`--orca-on` と、
エラー文から 1 回だけ学ぶ自動解決）は `9280515` で入っており、Windows 側で `relayd.exe` を
ビルドし直して再起動すれば次は `--on orca.sbx` が付く。最終状態は `RELAY_MCP_ADMINS = ""`、
Version ID `fbe15571-944c-49e0-8ad9-c4c2669d1df9`、テスト用 Service Token は削除済み。

2026-12-06 11:15〜11:20、**オーナーの実機を使わずに 1 周を通した**（この VM で daemon を起動。管理者あり:
Version ID `2674ee73-40bf-49d9-a0a6-dee9a92b5303`）: `/mcp` の `list_devices` でこの VM の device
（`orca` / linux/amd64）が `connected: true`、`send_message`（Developer）は `msg_64c430b98d10` で受理 →
daemon が `orca msg_a01f3e682b05` として配送 → 11:19:58 に `reply_received`、inbox に
`msg_ffa85b9d3a31`（`reply_to: msg_64c430b98d10`、本文「relay-self-20261206-1: Developer 受信・
1 行返信 OK…」）。**実 Cloudflare → 実 Orca → 返信まで通った。**

途中で環境側の罠が 1 つ: この VM のシェルから `relayd run` を起こすと Orca のエージェントセッション
環境（`ORCA_AGENT_SESSION_ID` / `ORCA_TERMINAL_HANDLE` など）を継承するため、`--orca-from term_…` が
別 caller として扱われ `consumer_fenced`（`--from` を外せ）で拒否される。daemon を起こすときはその
環境変数を外す（`env -u ORCA_AGENT_SESSION_ID -u ORCA_TERMINAL_HANDLE …`）か、`--from` を付けずに
自分のセッションとして動かす。Orca 側の同一性ルールで、daemon のコードの問題ではない
（ローカルの `go test` では再現しない）。最終状態は `RELAY_MCP_ADMINS = ""`、
Version ID `835969d9-a0a2-4bad-8682-9ee1963e2ef3`、Service Token（device 用 / MCP 用）は削除済み、
daemon は停止済み。

### 4.4.1 Muse で全登録端末を表示する

`RELAY_MCP_LIST_DEVICES_CLIENT_ID` は、指定した principal の `list_devices` にオフラインを含む全登録端末を表示する。
`list_bots`、配送、メッセージ参照・既読化には従来の権限が適用される。

1. 対象アカウントで Muse から既存の `/mcp` に接続する。Cloudflare Zero Trust の Access 認証ログで、
   接続時刻と MCP 用アプリが一致する許可イベントを探し、認証方式とユーザーのメールアドレスを確認する。
   この手順では JWT、Cookie、Service Token の secret の取得や共有は不要。
2. 同じ認証イベントで Access のユーザー ID を確認する。
3. `RELAY_MCP_LIST_DEVICES_CLIENT_ID` に `email:<メール>,sub:<ユーザー ID>` の形式で設定する。
   Worker は `/mcp` 用の検証済み JWT の `email` を ASCII の大文字・小文字を区別せず比較し、
   `sub` を完全一致で比較する。接頭辞のない値は従来どおり `clientId` と完全一致で比較する。
   実際の識別子は Cloudflare の binding で設定し、リポジトリに記録しない。未設定または空なら追加権限は付かない。
4. 反映後、Muse の `list_devices` に既知の登録端末が表示されることを確認する。
   同じアカウントの `list_bots` に別端末の ID を指定し、`device_not_visible` が返ることを確認する。

## 5. daemon 側（Windows）

PowerShell で `relayd.exe run` を起動する。

```powershell
relayd.exe run `
  --url wss://<relay-host>/ws/device `
  --orca "C:\path\to\orca.exe" `
  --token-file "$env:APPDATA\agent-relay\token.json"
```

`--orca` には Orca CLI の実体を指定する。トークンファイルには `client_id` と `client_secret` を
保存し、ユーザー専用 ACL を設定する。ログオン時に起動するタスクの例は
[Daemon の README](../../daemon/README.md#windowsタスクスケジューラ)を参照。

## 6. Muse 側
1. Muse の Custom Connector に `https://<relay-host>/mcp` を登録し、OAuth で認可する。
2. `initialize` → `tools/list` → `list_bots` → `send_message` → `list_messages` の順に試す。
3. Muse が OAuth 2.1 の動的クライアント登録に対応しているかは**未確認**。Access のアプリ設定（OAuth クライアント種別）は Muse の対応に合わせて決める。

## 7. 疎通の確認（順に）

新規接続を設定する前に、`<relay-host>` の `/healthz` が 200 を返し、
認証なしの `/mcp` と `/ws/device` が Cloudflare Access によって保護されていることを確認する。

以下は 2026-12-06 に旧ホストで確かめた結果（Access 有効化後。AUD 分割版の再デプロイ後も同じ）。

| 確認 | コマンド | 実測 |
|---|---|---|
| Worker 起動 | `curl -s https://<relay-host>/healthz` | 200 `{"ok":true,...,"deviceAuth":"access-jwt"}` |
| Access（MCP） | `curl -i -X POST https://<relay-host>/mcp`（JWT 無し） | 302 → `https://<team>.cloudflareaccess.com/cdn-cgi/access/login/<relay-host>?...&kid=1eb04c35…`（MCP 用アプリのログイン画面へ） |
| Access（MCP） | `curl -i https://<relay-host>/mcp` | 同じ 302（ブラウザで開いてもログインに飛ぶ） |
| device 認証 | `curl -i https://<relay-host>/ws/device`（Service Token 無し。Upgrade 付きも同じ） | 403（Cloudflare Access のエラーペ－ジ。ログイン導線なし） |
| 偽 JWT（MCP） | `curl -i -X POST …/mcp -H 'Cf-Access-Jwt-Assertion: <偽>'` | 302（Access が再ログインへ） |
| 偽 JWT（device） | `curl -i …/ws/device -H 'Cf-Access-Jwt-Assertion: <偽>'` | 403 |
| 偽 Service Token | `curl -i -X POST …/mcp -H 'CF-Access-Client-Id: x' -H 'CF-Access-Client-Secret: y'` | 401 |

他方のアプリの AUD を持つ JWT が 403 になることは、デプロイ済み環境では見えない（Access が先に
弾くので Worker まで届かない）。この段は workerd のテストで確かめている（§4.2）。

以下は人が実機で行う残りの確認:

| 段 | コマンド | 期待 |
|---|---|---|
| device 認証 | `relayd doctor` | `device auth ok`（Service Token 発行後） |
| WS | `relayd run` のログ | 接続と heartbeat |
| 配送 | MCP から `send_message` | `accepted`、daemon が実 Orca に配送 |
| 返信 | `list_messages` | `reply_received` / `has_reply: true` |

**正しい JWT で通ることは、ブラウザ無しでは確かめられない**: デプロイ済みの環境では Access が先に
検証するので、Service Token（device）かブラウザログイン（`/mcp`）が無いと Worker まで届かない。
AUD の経路ごとの使い分けは workerd のテスト（§4.2）で確かめている。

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
