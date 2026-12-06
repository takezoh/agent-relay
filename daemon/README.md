# relayd — Local Daemon（Go）

デバイスに 1 つ置く常駐プロセス。バイナリ名は `relayd`。Worker と WSS でつながり、`dispatch` を
`orca orchestration send` に変え、Bot からの返信をループバックの MCP tool
`send_message` で受ける。LLM は持たない。

設計と実機確認の記録:

- `docs/design/design-20261206-muse-bridge.md`（配送・返信の相関 F2/F4/F9、宛先解決、避ける設計）
- `docs/design/design-20261206-tech-selection.md`（Daemon は Go で合意）
- `docs/design/verify-20261206-local-mcp.md`（Go MCP を Bot から呼べたこと、stdio の落とし穴）

このディレクトリは Node の試作を置き換えたもの。**デプロイも push もしていない。**
実 Service Token の発行・保存、Cloudflare への接続、他の Bot への配送は行っていない。

## 構成

```text
(リポジトリのルート) go.mod     module github.com/takezoh/agent-relay, go 1.26
adapters/orca/               OrcaCliAdapter: Orca 固有のすべて（環境のサニタイズ・--from・--on の解決・失敗の分類）
daemon/
  cmd/relayd/main.go         subcommand: run / inventory / doctor / version
  cmd/relayd/run.go          配線: config → outbox → DeliveryPort → resolver → engine → local MCP → wss
  cmd/relayd/tools.go        Local MCP tool の登録（冪等。daemon の責任）
  cmd/relayd/inventory.go    `orca bot list --json` の表示
  cmd/relayd/doctor.go       設定と CLI の疎通検査（送信はしない）
  internal/config/           設定の読み込みと境界での検証。トークンは Secret 型で出力しない
  internal/wss/              Worker への WebSocket クライアント（再接続・heartbeat・常駐）
  internal/localmcp/         127.0.0.1 限定の Streamable HTTP MCP サーバー（send_message）
  internal/relay/            常駐ループと port（DeliveryPort / ReplyPort / TransportPort / StatePort / Clock）
  internal/dispatch/         状態機械・outbox（ファイル永続）・返信の記録と経路をまたぐ重複排除
  internal/device/           Bot 一覧の TTL 付き snapshot と配送時の再解決
  internal/wire/             Worker と共有するフレームの型（契約は protocol/）
```

依存は 2 つだけ: `github.com/modelcontextprotocol/go-sdk`（MCP）と
`github.com/coder/websocket`（WS）。TLS は stdlib。単一バイナリになる
（linux/amd64 で約 14 MB、windows/amd64 へはクロスビルド 1 コマンド）。

## 設定

フラグが環境変数より優先。どちらも無ければ既定値。`run` と `doctor` は
同じ設定を読む。

| フラグ | 環境変数 | 意味 | 既定 |
|---|---|---|---|
| `--url` | `AGENT_RELAY_WS_URL` | Worker の `/ws/device`（`wss://`。ローカル Worker だけ `ws://`） | 必須 |
| `--device-name` | `AGENT_RELAY_DEVICE_NAME` | Device の表示名 | ホスト名 |
| `--token-file` | `AGENT_RELAY_TOKEN_FILE` | Service Token の JSON ファイル（0600） | なし |
| なし | `AGENT_RELAY_CLIENT_ID` / `AGENT_RELAY_CLIENT_SECRET` | Service Token を環境変数で渡す | なし |
| `--state-dir` | `AGENT_RELAY_STATE_DIR` | outbox と loopback トークンの置き場 | `os.UserConfigDir()/agent-relay` |
| `--orca` | `ORCA_BIN` | Orca CLI の実体 | `orca` |
| `--orca-on` | `AGENT_RELAY_ORCA_ON` | Bot が居る Orca サーバー（`orca orchestration send --on` に渡す）。空なら自動解決 | なし |
| `--self-bot-id` | `AGENT_RELAY_SELF_BOT_ID` | このデバイス自身の Bot の UUID。一致したときだけ `--chat new` | なし |
| `--orca-from` | `AGENT_RELAY_ORCA_FROM` | 配送時に `--from` に渡す Orca handle | なし |
| `--orca-mailbox` | `AGENT_RELAY_ORCA_MAILBOX` | フォールバックでポーリングする Orca terminal handle | なし |
| `--sanitize-orca-env` | なし | Orca CLI の子プロセスから継承したセッション変数を取り除く | off |
| `--mcp-addr` | `AGENT_RELAY_MCP_ADDR` | Local MCP の待受（ループバックのみ） | `127.0.0.1:8765` |
| `--tool-name` | `AGENT_RELAY_MCP_TOOL_NAME` | Bot に登録する MCP サーバー名（`-` 不可） | `agent_relay` |
| `--send-type` | `AGENT_RELAY_SEND_TYPE` | `orca orchestration send` の `--type`（値を解釈しない。dry-run にも出す） | `question` |
| `--heartbeat` | なし | WS ping の間隔 | 30s |
| `--snapshot-ttl` | なし | Bot 一覧 snapshot の有効期間 | 5m |
| `--send-timeout` | なし | `orca orchestration send` 1 回の上限 | 120s |
| `--orca-timeout` | なし | 送信以外の Orca CLI 1 回の上限（`bot list` / `--version` / `tools add`） | 20s |
| `--reply-poll` | `AGENT_RELAY_REPLY_POLL_MS` | mailbox のポーリング間隔（mailbox を有効にしたときだけ意味を持つ） | 20s |
| `--reconnect-base` / `--reconnect-max` | なし | 再接続の指数バックオフ | 1s / 60s |
| `--dry-run` | なし | CLI を起動せず argv を stderr に出す | off |
| `--register-tools` | なし | 起動時と Bot 発見のたびに `orca bot tools add` で Local MCP tool を登録する（冪等） | **on** |
| `--outbox-limit` | なし | outbox に残すメッセージ数 | 2000 |

従来 `--orca-from` で送信元と mailbox を兼ねていた構成では、両方のフラグに同じハンドルを指定してください。
既定では Orca CLI は親プロセスの環境を継承します。`--sanitize-orca-env` を指定した場合、配送で
`consumer_fenced` が返ると `ORCA_*` をすべて取り除いて一度だけ再試行します。

### `ORCA_BIN` は Orca CLI を指す（デスクトップアプリではない）

`ORCA_BIN`（`--orca`）には **Orca の CLI**（`orca` コマンド）の実体を指定する。
`C:\Users\<user>\AppData\Local\Programs\orca\Orca.exe` のような**デスクトップアプリ本体を指すと、
`Orca.exe bot list` が GUI を起動して返らず、daemon と `doctor` が止まる**。CLI の場所が分からない
ときはシェルで `orca --version` が返る実体を探し、そのパスを渡す（Windows なら `where orca`、
PowerShell なら `Get-Command orca`）。このリポジトリの開発 VM では `/home/agent/.orca/cli/bin/orca`。

### Bot が別の computer / server に居る場合（`--orca-on`）

Bot は Orca の別サーバー（例: `orca.sbx`）に居ることがあり、その場合は
`orca orchestration send --to bot:<uuid>` だけでは
`There is no bot named … on this computer … use --on <server>` と拒否される。
`--orca-on <server>`（`AGENT_RELAY_ORCA_ON`）を設定すれば `--on <server>` を付けて送る。

未設定のときは 1 段だけ自動解決する: `orca bot list --json` の Bot に `server` / `on` / `host` /
`environment` があればそれを正とし（実測した JSON にはこの項目が無いので、実際は次の経路になる）、
送信が `--on <server>` を含むエラーで失敗したときに限り、**その server を使って 1 回だけ再試行**する
（再試行は 1 回まで。解決した根拠は `orca host: orca.sbx (from bot list|from retry)` として 1 行ログに出る）。

### Orca CLI の失敗モードと回復（adapter が吸収する）

Orca 固有の失敗は `adapters/orca.OrcaCliAdapter` の中だけで扱い、`Delivery` には漏らさない。
失敗は英語の文ではなく型付きの理由（`orca.Reason`）にし、回復の回数はどれも上限付き。

| 症状（実測） | 原因 | adapter の動き |
|---|---|---|
| `no_active_sender_terminal` | CLI が送信元の terminal / session を要求する | `--from` が設定されていれば最初から付ける。無ければ回復できないので 1 回で諦め、理由を返す（無限再試行しない） |
| `consumer_fenced` | daemon が Orca の agent session 環境を継承し、別 caller と判定される | すべての CLI 呼び出しで `ORCA_AGENT_SESSION_ID` / `ORCA_TERMINAL_HANDLE` / `ORCA_CHAT_SCRATCH_DIR` を落とす。それでも fence されたら **ORCA_* を全部落として 1 回だけ再実行**し、2 回目は理由を返す |
| `--on <host>` 必須 | 配送先 Bot が別 computer / server に居る | `bot list` → 拒否文から 1 回だけ学習 → キャッシュ（上記） |
| timeout | CLI が返らない（GUI の Orca.exe 等） | 打ち切って「unknown」（送れたか分からない）。再送しない |
| `not_found` | Bot が居ない | 理由を返す。再送しない（Worker が再送フレームを出せば 1 回だけ試す） |
| terminal-only mailbox | mailbox が端末に紐づく | 警告を 1 行だけ出し、返信自体は読む。常設では tool 経路を使う |

これらの回復は `daemon/internal/relay/fake.Orca` が同じ失敗を再現し、
`daemon/internal/relay/orca_failure_test.go` が固定している（実機なしで回帰を検出できる）。

daemon 側の防御として、CLI の起動には必ず上限がある: 送信以外は既定 20 秒（`--orca-timeout`）、
送信は 120 秒（`--send-timeout`）。`--version` は 3 秒で打ち切り、返らなければ「これは CLI ではない
（デスクトップアプリの可能性）」と `doctor` が明示する。上限を超えたときのエラーは
`orca CLI did not answer within 20s` のように固定文で、プロセスは `exec.CommandContext` で殺す。

検証は境界で行う。URL の scheme / host、トークンの pair（片方だけなら拒否）、
`self-bot-id` の UUID 形式、MCP addr のループバック、状態ディレクトリの作成、
バックオフの大小関係。`doctor` は全項目を並べて出す（最初の 1 件で止めない）。

### 秘密の置き場

- Service Token: 環境変数、または `--token-file` の JSON
  `{"client_id":"…","client_secret":"…"}`。Unix では 0600 以外を拒否する
  （Windows は ACL を見ないので、利用者の責任でユーザー専用の場所に置く）。
- loopback トークン: `run` の起動時に 256 bit を生成し、`<state-dir>/mcp-token`
  に JSON（`token`, `url`, `created_at`）で **0600** 書く。
- `config.Secret` は `String` / `GoString` / `MarshalJSON` が `[redacted]` を返す。
  ログ・`doctor`・エラーには値ではなく出所（`environment` / `file:…`）だけを出す。

## 起動

```sh
cd daemon
go build -o relayd ./cmd/relayd

# 設定の検査（送信しない）
./relayd doctor --url wss://relay.example.com/ws/device --token-file ~/.config/agent-relay/token.json

# Bot 一覧（読み取りのみ）
./relayd inventory
./relayd inventory --json

# 常駐（Ctrl-C / SIGTERM で終了）
./relayd run --url wss://relay.example.com/ws/device --token-file ~/.config/agent-relay/token.json

# 何も送らずに配送計画だけ見る
./relayd run --dry-run --url ws://127.0.0.1:8787/ws/device
```

### `run` は常駐プロセス（切断しても終わらない）

`run` は**常駐前提**で、WS が切れたとき・handshake に失敗したとき・heartbeat が通らないとき・
Worker が 401/403 を返し続けるときも、**指数バックオフ（1s → 60s 上限 + ジッタ）で再接続し続ける**。
止まるのは **Ctrl-C / SIGTERM / サービスの停止**だけで、自分から終了しない（終了すると device が
黙って offline になり、誰も気づかないまま届かなくなるため）。ログには理由コードだけを出す
（`credential_rejected_403`、`handshake_http_502`、`dial_failed`、`hello_failed`、`read_failed`、
`heartbeat_failed`、`timeout`。トークンの値は出さない）。

**設定エラーは例外で、即座に終了する**: Worker URL・Service Token が無い、state dir が書けない、
loopback の port が使えない、などは再試行しても直らないので `run` は起動時にエラーで止まる
（黙って再接続し続けない）。常駐化の例は次の節。

`run` の起動時に stderr へ出すもの: 接続先の host（path/query は伏せる）、
トークンの出所、state dir、Local MCP の URL（トークンは `<token>` と伏せる）と
トークンファイルのパス。stdout は診断に使わない。

## 常駐化（例。**自動登録はしない**）

どちらも例示であり、このリポジトリは OS の設定を書き換えない。

### Linux（systemd, user unit）

`~/.config/systemd/user/agent-relay.service`:

```ini
[Unit]
Description=Agent Relay daemon (relayd)
After=network-online.target

[Service]
Type=simple
ExecStart=%h/bin/relayd run --token-file %h/.config/agent-relay/token.json --url wss://relay.example.com/ws/device
Restart=on-failure
RestartSec=5
# 秘密は EnvironmentFile ではなく 0600 のファイルに置く
Environment=AGENT_RELAY_STATE_DIR=%h/.local/state/agent-relay
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now agent-relay.service   # ← 人が実行する
journalctl --user -u agent-relay -f
```

### Windows（タスクスケジューラ）

```powershell
# 例: ログオン時に起動するタスク。管理者権限は不要（HKCU の資格情報を使う場合）
$action  = New-ScheduledTaskAction -Execute "$env:LOCALAPPDATA\agent-relay\relayd.exe" `
  -Argument "run --token-file `"$env:APPDATA\agent-relay\token.json`" --url wss://relay.example.com/ws/device"
$trigger = New-ScheduledTaskTrigger -AtLogOn
$settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) `
  -StartWhenAvailable
Register-ScheduledTask -TaskName "AgentRelay" -Action $action -Trigger $trigger -Settings $settings
```

- 秘密は `%APPDATA%\agent-relay\token.json`（ユーザー専用 ACL）に置き、引数や環境変数に
  実際の値は書かない。DPAPI で暗号化する場合は復号した値を
  `AGENT_RELAY_CLIENT_ID` / `AGENT_RELAY_CLIENT_SECRET` に渡す小さなラッパーが要る
  （未実装。下の「残作業」）。
- タスクの登録・自動更新はこの実装では行わない。

## Daemon ↔ Worker のフレーム（契約の正は `protocol/`）

同じ表を `protocol/README.md` に置いている（schema と fixtures もそこ）。ここは
その写しで、両側の README が食い違わないようにしている。Daemon 側の型は
`daemon/internal/wire/frames.go`、Worker 側のパーサは `server/src/protocol.ts`。

| フレーム | 送信側 | 必須項目 | 意味 |
|---|---|---|---|
| `hello` | daemon → router | `type`, `protocol`, `device{client_id,name,platform,daemon_version}`, `bots[{bot_id,name}]`（`specialty` / `paused` は任意）, `observed_at`（任意） | 接続のたびに 1 回。版と Bot snapshot、その観測時刻 |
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

`hello` は接続のたびに 1 回だけ送るので、Bot の増減は Daemon が再接続したときに反映される。
接続（と再接続）のたびに `orca bot list --json` を読み直し、`observed_at` にその完了時刻
（RFC 3339）を載せる。読み取りに失敗したときは、キャッシュがあればその snapshot と本当の
観測時刻を、無ければ `observed_at` 無しの hello を送る（空の一覧で Worker 側の snapshot を
消さないため。規則は `protocol/README.md`）。

Device の同一性は WebSocket の tag / attachment（認証済み credential 由来）だけで
決める。フレーム内の自己申告（`hello.device`）は表示用。

## 状態機械（outbox）

`<state-dir>/outbox.json`（0600、temp + rename で原子的に書く）。

```text
received ──▶ sending ──▶ delivered ──▶ reply_received
                  │            │              │
                  ├──▶ failed ──┘（Worker の再送フレームで sending へ戻れる）
                  └──▶ unknown ──▶ reply_received（返信は届いた証拠）
                         ▲
        delivered ───────┘（router が delivery を知らない = error フレーム）
                                                 │
                                   replies[] に N 通（状態は変わらない）
```

- Worker から `error` フレーム（`unknown_message` など）を受けたら無視しない。`message` が指す
  relay の id を outbox で引き、その delivery を `unknown` に落としてログに残す。Bot がまだ
  メッセージを持っている可能性があるので `failed` とは言わない（再送もしない）。すでに
  `reply_received` の依頼は戻さない（拒否された返信は delivery の成否ではない）。

- 1 依頼に返信は N 通。`replies[]` に追記するだけで、2 通目以降は状態を変えない
  （`reply_received` は「最初の返信が来た」の意味）。各返信は `kind`（`reply` /
  `progress` / `error`）と本文を持ち、Router では独立したメッセージになる。

- `delivered` の再配送フレームは**ACK を繰り返すだけ**で、2 回送らない。
  この記録はディスクに残るので、Daemon を再起動しても二重配送にならない。
  Worker は ack を失った `dispatching` を期限で `queued` に戻して再送する（C-7）が、
  その再送もこの経路に入るので、**Orca CLI を実行した後に ack が落ちても二重配送しない**。
- `sending` の重複フレームは `in_flight` で NACK。
- `unknown` は「送ったか分からない」。`orca` の timeout、シグナル、JSON を
  返さない非ゼロ終了がこれになる。**自動再送しない**（`nack` の `code` は
  `unknown_outcome`）。Worker はこの `code` を見て行を `unknown` にし、再送しない
  （契約: `protocol/README.md` §失敗の語彙）。人が Orca 側を確認するか、Bot からの
  返信が届いて `reply_received` になるまで残る。
- 明確な拒否（JSON の `error.code`、実行ファイルが起動しない）は `failed`。
  Worker が同じメッセージを再送すれば 1 回だけ再試行する。
- `message_id` → `idempotency_key`（フレームに無ければ `message_id`）→
  `request_id`（Orca の `messageId`）の対応を 1 レコードに保持する。
- `send_message(reply_to=…)` は `message_id` / `request_id` / `idempotency_key` の
  どれでも照合する。**記録に無い値は拒否する。**
- **Worker へ送る `reply.request_id` は relay の `msg_…` だけ。** Bot や mailbox が Orca の
  messageId を渡してきても、outbox で relay の id に解決してから送る（対応が無い返信は送らず、
  `unknown reply id: N` と件数だけログに残す）。Orca の id は `orca_message_id` に載る。
- 返信は `via`（`mcp_tool` / `mailbox`）を持つ。重複判定は経路ごとの規則と、経路を
  またぐ規則の 2 段:
  - 同じ経路の再送: Local MCP は「同じ `kind` + 同じ本文」、Orca mailbox は
    メール自身の Orca messageId で判定する（同じ id を 2 回読まない。本文が同じでも
    別のメールなら別の返信）。どちらも `duplicate: true` で、新しい行もフレームも作らない。
  - 経路をまたぐ同一の返答: 本文が同じで `via` が違うものは 1 件に畳む（Bot が tool と
    mailbox の両方で同じ答えを返しても、Router には 1 通しか載らない）。

## Local MCP（Bot からの返信）

- 待受は 127.0.0.1 のみ。`--mcp-addr` がループバックでなければ起動しない。
- transport は **Streamable HTTP**（stdio ではない）。stdio は Orca が子プロセスを
  持ち、`bot tools rm` の後も残った（`verify-20261206-local-mcp.md` §6）。常駐する
  Daemon がソケットの持ち主である方が寿命と一致する。応答は SSE（V1 で実機確認した
  経路と同じ既定）で、セッションは持たない（stateless）。
- 認証は起動時に生成する loopback トークン。`Authorization: Bearer <token>` か、
  URL の `/t/<token>/mcp` のどちらか。
  **URL 形式を用意している理由**: `orca bot tools add <url>` はヘッダを指定できない
  （検証 V1 の usage に header 引数が無い）。Orca に渡す URL は
  `http://127.0.0.1:8765/t/<token>/mcp` になる。
- tool は 1 つ:

  | 名前 | 引数 | 返すもの |
  |---|---|---|
  | `send_message` | `reply_to`（必須）, `content`（必須）, `kind`（任意） | `accepted`, `message_id`, `request_id`, `state`, `duplicate` |

  `kind` は `reply`（既定）/ `progress` / `error`。旧綴りの `answer` は `reply` の別名として
  受理し、それ以外の値は `isError` にする（契約: `protocol/README.md`）。

  `reply_to` は**同じ依頼に何度でも使える**。1 通目（`reply_received` に進む）も
  2 通目以降（状態はそのまま）も、それぞれ `reply` フレームとして Router に送られ、
  Router では別々のメッセージ（`direction: "received"`）として残る。同じ呼び出しの
  再送だけが `duplicate: true` になり、フレームを送らない。フレームを送れなかった
  場合（ソケット断）はログに残す: 返信は outbox に記録済みなので、Bot に再送させない。

  Bot から見える名前は `mcp__agent_relay__send_message`（`-` は `_` に正規化される）。
- Bot が `reply_to` を知る手段として、Daemon は配送本文の末尾に返信規約を付ける:

  ```text
  ---
  [agent-relay] To reply, call mcp__agent_relay__send_message with reply_to="msg_…" and your answer in content.
  ```

  返信はこの tool が主経路で、mailbox は `--orca-mailbox` を明示したときだけ動く opt-in の
  フォールバック（端末に紐づくため常設では使わない）。
- tool の登録は daemon の責任（`--register-tools`、既定 on）。起動時と hello /
  `bots_refresh` の snapshot ごとに、まだ登録していない Bot にだけ `orca bot tools add`
  を呼ぶ（`toolNameTaken` は登録済みとして成功扱い）。失敗したら 1 行の警告を出し、
  次の snapshot で再試行する。登録後は新しい Bot セッションを開始し、そのセッションで
  tool を使う。既存セッションが tool を持たない場合は、設定済みの mailbox から返信を受け取れる。
- 不正な入力（`reply_to` 空、`content` 空、64 KiB 超）は tool の `isError` として
  Bot に返す。プロセスは落とさない。

## テスト

Go の module はリポジトリのルートにあるので、コマンドもルートで実行する
（`daemon/` から `go test ./...` すると `daemon/` 配下だけになる）。

```sh
go vet ./...
go test ./...
go test -race ./...
GOOS=windows GOARCH=amd64 go build ./daemon/cmd/relayd
```

158 ケース（サブテスト含む、skip なし）。fake で確かめていること:

| 対象 | 内容 |
|---|---|
| `adapters/orca` | 引数配列が固定（本文・件名が argv に出ない）、自分の Bot だけ `--chat new`、UUID 以外を拒否、`messageId` のパース、警告行の読み飛ばし、`toolNameTaken` を成功扱い、timeout は `unknown`、JSON 付き非ゼロ終了は `refused`、JSON 無し非ゼロ終了は `unknown`、起動失敗は `refused`、実スクリプトで `$(…)` や `;` がリテラルなまま渡ること |
| `internal/wss` | 実 WebSocket サーバーに対する hello → dispatch → ACK の往復、サーバー切断後の再接続、heartbeat の ping、401/403 でも終了せず再試行（理由コードをログ）、バックオフとジッタ、同じ dispatch を 2 回受けて Orca 送信が 1 回・ACK が 2 回 |
| `internal/localmcp` | `send_message` の一覧と schema、既知 `reply_to` の受理、未知 `reply_to` の `isError`、必須入力の検証、トークン無し/誤りは 401、パス形式のトークン、非ループバックの RemoteAddr は 403、`0.0.0.0` の待受を拒否、トークンファイル 0600 |
| `internal/dispatch` | 遷移表の全辺と不正遷移、重複配送の抑止（再起動を跨ぐものを含む）、`unknown` の記録と自動再送拒否、`failed` からの明示再試行、宛先解決失敗、空本文、返信の 3 キー照合、同一返信の冪等と上書き拒否、mailbox の mail id による重複判定、経路（`via`）をまたぐ同一返答の 1 件化 |
| `internal/device` | TTL キャッシュ、接続時と要求時の読み直し（`Refresh`）とその観測時刻、配送時の毎回再読み、同名の曖昧、不在、UUID 以外 |
| `internal/config` | Secret が fmt/JSON に出ない、フラグ > 環境 > 既定、URL/トークン/UUID/loopback の検証、トークンファイルの権限、`--orca-on` の解決 |
| `internal/relay` | port の宣言（`DeliveryPort` / `ReplyPort` / `TransportPort` / `StatePort` / `Clock`）、`bots_refresh` の応答（snapshot / `cli_timeout` / `bot_list_failed`）、返信ヒント・観測時刻の純関数、Orca CLI の失敗モードと回復（`consumer_fenced` の環境サニタイズ再試行・2 回目で諦める、`no_active_sender_terminal` は `--from` が無ければ再試行しない、`--on` の 1 回だけの学習とキャッシュ、timeout で諦める、terminal-only mailbox の警告 1 行）、mailbox の `requestId` 解決と未知 id の件数ログ |
| `cmd/relayd`（ローカル E2E） | fakeTransport の dispatch → daemon ack → fakeOrca への送信（`--on orca.sbx` を 1 回だけ学習）→ orca ack（delivered）→ 返信（mailbox / tool の両方）→ reply フレーム（reply_received）、両経路で同じ返答は 1 件、どちらも無ければ delivered のまま、および送信を拒否させると nack になり返信が載らないこと |
| `cmd/relayd`（tool 登録） | Bot ごとに 1 回だけ `bot tools add`（同じ snapshot が何度来ても増えない）、失敗は 1 行の警告で次の snapshot に再試行、id / name の欠けた行は捨てる |

### ローカルで検証できること / 実機でしか検証できないこと

境界は `daemon/internal/relay/ports.go` に 1 か所で宣言してある。副作用はすべて port
（`DeliveryPort` = 送る、`ReplyPort` = 返信を引く、`TransportPort` = Worker の socket、
`StatePort` = outbox、`Clock`）で、状態機械（`internal/dispatch`）・bot snapshot
（`internal/device`）は引数で受ける純粋な部分として分けてある。`Delivery` は relay の値
（message id・bot id・件名・本文）だけを持ち、Orca の message id・server host・terminal handle は
含まない。Orca 固有のすべて（子プロセスの環境のサニタイズ、`--from`、`--on` の解決、失敗の分類と
1 回だけの再試行）は `adapters/orca` の `OrcaCliAdapter` が吸収する。そのため **配送から返信までを
ネットワーク・実 Orca・Cloudflare なしの `go test` で通せる**（`daemon/internal/relay/fake` と
`cmd/relayd/local_e2e_test.go`）。

ローカルのテストで確かめられること:

- フレームの往復と 2 段 ACK（daemon ack → orca ack）、`queued → dispatching → delivered → reply_received`
- `--on` の解決（未設定 → 拒否文から 1 回だけ学習して再送。bot list が server を出す場合はそちらが優先）
- 返信の取り込み（mailbox の `requestId` 照合 → `reply` フレーム）
- 失敗の現れ方（送信拒否 → nack、返信なし）、再送・冪等・宛先解決などの状態機械の全辺
- 設定の検証、secret が出力に載らないこと

実機でしか確かめられないこと（日常の検証には含めない）:

- Cloudflare Access の実 JWT（Service Token の受理、`ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP` の経路別検証）
  と、Access 越しの WSS/TLS 接続
- 実 Orca CLI の実挙動（`orca bot list --json` の形、`--on` に渡す値、実 Bot の返信が mailbox に載るか）
- Muse などの MCP クライアントの接続（OAuth / Service Token ヘッダ、Connector 設定）

実機 1 周の手順は `docs/operations/deploy-cloudflare-muse.md` に残してあるが、**日常の確認は
ローカルテストで完結**させる（オーナーの実機を毎回使わない）。

## Go へ移植して保持した挙動（Node 版から）

1. `orca bot list --json` を**配送のたび**に読み直し、`bot:<uuid>` 以外を `--to` に
   渡さない（名前のキャッシュで送らない）。
2. Orca CLI は実行ファイル + 引数配列。シェル文字列連結をしない。本文は stdin
   （`--body-file -`）。
3. `dispatch` の `message_id` を重複排除し、同じメッセージを 2 回送らない。ACK には
   Orca の `messageId` を載せる（これが返信の `requestId` になる）。
4. 宛先が自分自身の Bot のときだけ `--chat new` を付ける（設計 F3）。
5. 再接続は指数バックオフ（1s → 60s 上限）+ ジッタ。切断中は送らず、Worker 側の
   `queued` が待つ。
6. 返信の照合は `payload.requestId` = 送った `messageId`（設計 F4/F9）。
7. `--from` は名乗りであって認証ではない（設計 F10）。権限判定に使わない。

Node 版から増えたもの: Local MCP サーバー、ファイル永続の outbox と `unknown`、
`EnsureTool`、`inventory` / `doctor`、heartbeat、常駐（切断・401 でも再接続し、止めるのは利用者だけ）。

## 設計からの逸脱・実装上の判断

| 判断 | 理由 |
|---|---|
| 返信規約を本文末尾に付ける | Bot が `send_message(reply_to=…)` に使う値を知る手段が他に無い。F4/F9 の mailbox 相関は併存させる。本文を変えたくない場合は `Engine.ReplyHint` に nil を渡す（`run` では常に付く） |
| `--register-tools` は既定 on | 新規 Bot セッションで使う Local MCP tool を daemon が登録する（設計 2.2）。冪等（登録済みは `toolNameTaken` を成功扱い、Bot ごとに 1 回だけ）なので、再起動しても二重登録しない。`--register-tools=false` で切れる |
| MCP のトークンを URL パスにも置く | Orca の URL source 登録にヘッダ指定が無い。ループバック限定 + 0600 ファイルという前提は変えない |
| `unknown` から `reply_received` への遷移を許す | 返信が届いたことは配送された証拠。再送はしないので二重配送の危険は無い |
| `idempotency_key` はフレームに無ければ `message_id` | Worker の dispatch フレームは key を運ばない。対応関係は outbox に残す |
| `bot list` の不正行は捨てる（エラーにしない） | Node 版と同じ。1 行の欠損で全配送を止めない |
| mailbox の無効時は警告しない | tool が主経路で、mailbox は opt-in の劣化経路（端末を閉じると返信が失われる）。警告すると常設の推奨構成で毎回警告が出る。代わりに「mailbox off / on」を 1 行ログに出す |
| 経路をまたぐ同一返答は 1 件に畳む | Bot が tool と mailbox の両方で同じ答えを返すことがある。本文が同じで `via` が違うものを重複として扱わないと、Router に同じ返信が 2 通載る |
| 1 依頼 : N 返信を `replies[]` で持つ | 返信を独立メッセージにする以上、上書き（`reply` 単数）では 2 通目が消える。状態は「最初の返信」だけを表し、本文は追記のみ（MCP の再送は本文 + kind で重複判定、mailbox は mail id で判定） |
| `reply_received` から出る遷移を持たない | 返信は状態遷移ではなく追記。`replies[]` が増えても依頼の配送状態は変わらない |
| outbox の `reply` → `replies` は移行を持たない | 未デプロイで、旧 `outbox.json` を読む相手がいない。旧ファイルの `reply` は無視され、その依頼の返信本文だけが読めなくなる（状態は残る）。必要なら状態ディレクトリを作り直す |

## 残作業・実機で必要な確認

- **Windows 常駐**: タスクスケジューラ / サービスとしての起動、ログオン前起動、
  再起動後の outbox と loopback トークンの扱い。この環境ではクロスビルドまでしか
  確認していない。
- **Service Token の置き場**: Windows の DPAPI / 資格情報マネージャに置く場合の
  復号ラッパー（未実装）。Linux は 0600 ファイルで確認済み。
- **Worker との疎通**: 実 Worker / DO は未デプロイなので、`hello` → `dispatch` →
  `ack` → `reply` は fake の WS サーバーでしか通していない。
- **Bot からの実呼び出し**: `orca bot tools add <url> --name agent_relay --bot <name>`
  と Bot からの `send_message` は未実施（他の Bot を起こさない約束のため）。
  `--register-tools` は既定 on になったが、実 Bot への登録はオーナーの了承後に行う。
- **mailbox フォールバック**: `--orca-mailbox` に渡す terminal handle の用意（その handle を
  持つ端末でしか `orca orchestration check --terminal` は実行できない）。常設では使わない。
- **Bot 増減の反映**: 再接続時の `hello` と、Worker からの `bots_refresh` 要求に答えるとき
  （`bots_snapshot` / `bots_refresh_failed`）に snapshot を送る。周期更新は無い。
  接続を保ったままの差分送信は未実装（Worker 側にフレームが無い）。
- **mailbox の消費**: `--peek` で読むため、返信は Orca 側に残る。消費（`--ack` 等）
  の要否は未確認。
- **二重実装の禁止**: Node 版（`src/`, `test/`, `package.json`）は削除済み。
  ルートの `package.json` の `npm test` は `npm --prefix server test`（server 側の vitest）を
  呼ぶだけ。Go 側のテストはリポジトリのルートで `go test ./...`（daemon と adapters/orca の両方）。
