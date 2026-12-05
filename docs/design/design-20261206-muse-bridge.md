# Muse ↔ Orca Bots 接続の計画（2026-12-06）

元資料: `orca-remote-mcp-muse-handoff-20261206.md`（設計方針の引き継ぎ。実装・疎通は未実施）。
この文書は、元資料の Phase 0（Orca 契約の実機確認）を実際の Orca 1.4.286 で確かめた結果と、それに合わせて修正した計画を持つ。

## 1. 実機で確かめたこと（Orca CLI 1.4.286, 2026-12-06）

| # | 確認項目 | 結果 |
|---|---|---|
| F1 | Bot 発見と安定 ID | `orca bot list --json` は `bots[]` に `id`（UUID）, `name`, `agent`, `paused`, `linked`, `specialty`, `chats{count,home,current}`, `self` を返す。**Bot ごとの安定 UUID がある**。元資料の「安定 ID を内部キーにする」は成立する |
| F2 | CLI からの直接配送 | `orca orchestration send --to bot:<name> --type handoff --subject <s> --body-file <f> --json` が通り、`{"ok":true,"result":{"messageId":"msg_94a0b5e1835c",...}}` を返す。配送先は Bot の**標準受信機構**（新しいチャットが作られ、Bot が本文を受け取って応答した） |
| F3 | 自分自身への配送 | 実行中の Bot の現在チャットに対して `--to bot:<自分>` は `already in that chat` で拒否される。`--chat new` を付けると通る。Daemon は必ず「別の Bot」を宛先にするので実害はないが、テストでは `--chat new` が要る |
| F4 | 返信の相関 | 発信側には、送った `messageId` を `requestId` に持つ**応答メッセージ**が返る（`botAnswer` を含む）。元資料の「外部送信元では標準の返信ルーティングが成立する前提を置かない」は、少なくとも Orca 内の CLI 発信では**相関が返る**方向に修正できる。Daemon 相当の素のシェル発信でも返ることを F9 で確認した |
| F5 | MCP Tool の提供単位 | CLI には **Bot 単位**の `bot tools` / `bot tools add` / `bot tools rm` / `bot tools connect` がある（「Bot 自身の tool」＋ Claude Code/Codex から継承）。419 コマンドの schema に **Host 単位の MCP 設定コマンドは無い** |
| F6 | 配送の意味 | `send` の結果は「accepted（Bot が持った）」で、Bot の処理完了ではない。完了は F4 の応答として別メッセージで来る |
| F7 | Bot の UUID 宛 | `--to bot:<UUID>` も通る（Developer の `c915bfa1-c423-4deb-96f3-3552d45f0222` へ `--chat new` で送信し `msg_0219ae473770`）。名前一意に依存しなくてよい |
| F8 | 他の Bot（idle）への配送と起動 | コーディネータが実機で確認。`--chat` 無しで相手の Home チャットへ届き（`msg_9ad53030c63c`）、休止中の Bot が配送で起動して数十秒で応答した。受信側の mail には送信元セッションの handle が付く（本文の自称ではない）。実行中 Bot のターン中への配送は未実施 |
| F9 | 外部プロセス相当の発信と相関 | `orca terminal create` で作った素のシェル（`ORCA_TERMINAL_HANDLE` のみ、agent session 無し）から F7 の UUID 宛を送信。約 1 分後に**その terminal handle の mailbox** へ `msg_5d74b9d681cb` が届き、`payload.requestId` = 送った `msg_0219ae473770`、`thread_id` も同じ、`botAnswer` 付き、`from_handle` は相手 Bot の `orca_session_id:...`。F4 の相関は agent session 発信に限らない |
| F10 | `--from` に渡せるもの | agent session に束縛されたプロセスは自分の handle 以外を渡すと `consumer_fenced` で拒否（`--from orca_session_id:<uuid>` のみ）。`ORCA_*` の identity を外したプロセスは `no_active_sender_terminal` で、`--from` に「自分の terminal handle」を要求する。**素のシェルからは `--from` の値を検証していない**（`term_9999…`、`terminal:abc123`、`run:…`、`dispatch:…`、`daemon` のいずれも sender として通り、エラーは宛先解決で初めて出た）ので、sender handle は名乗りであって認証ではない |
| F11 | `bot tools add` の冪等性 | 保存先は `~/.orca/bots/<name>/.orca/bot-tools.json` の `{"servers":[…]}` で、**name がキー**。同じ source・同じ name の 2 回目は `runtime_error` / `data.botFailure.code="toolNameTaken"` で拒否され、重複は作られない。source が同じでも name が違えば通る（source では重複排除しない）。URL source は到達性を検証する（`Can't reach this app.`）が、コマンド source は検証しない（`node -e 0` が通った） |
| F12 | `bot create --template` の中身 | アプリ内の template 定義のフィールドは `id, category, name, line, firstChat, mascot, watches, does, reports, connectors, schedules, events, skills, example` で、**tool / MCP を持てるフィールドが無い**（`connectors` は OAuth サービス、`skills` は同梱 skill）。`bot create` 自体もカード提案のみで、所有者が押すまで Bot は作られない。template で tool を引き継ぐ手段は無い |

## 2. 元資料からの修正点

1. **Host MCP を一度設定して全 Bot**（元資料 §5・§11 Phase 0）は、1.4.286 では成立しない。Tool は Bot 単位で `bot tools add`。しかも「Bot 自身の tool」なので、Bot を作るたびに 1 回の登録が要る。
   - 対策候補: (a) Bot 作成時の template に tool を含められるか（`bot create --template` の実体を確認）、(b) 新規 Bot 検知時に Daemon が `bot tools add` を冪等に適用する（Daemon は Bot 一覧を取れるので実行可能。ただし「外部システムへの個別登録をしない」という元資料の原則とは別物で、これは Orca 内の設定なので許容範囲）、(c) Bot 側は Daemon を tool として持たず、Daemon が本文に返信手段を書く（元資料 §6 の「本文に返信規約を含める」）。
   - 推奨: (b) を基本にし、(a) が使えるなら併用。Bot ごとに人が設定する運用にはしない。
2. **返信経路**は F4 のとおり相関が返るので、Daemon は「送信 → requestId を保持 → 応答メッセージを対応付けて Remote Inbox に書く」で閉じられる可能性が高い。MCP の往復を Bot 側に要求しない分、元資料より単純になる。Daemon 相当（素のシェル）の発信でも同じ相関が返ることは F9 で確認済み。
3. **宛先の指定**は `bot:<name>` と、安定 UUID の両方を試す。同名 Bot が複数デバイスにある場合に備え、Orca 内では名前一意でなくても `device_id + bot_id(UUID)` で一意になるため、Daemon は UUID を基本にする（`--to bot:<UUID>` は F7 のとおり通る）。
4. **sender handle は認証ではない**（F10）。素のシェルは任意の `--from` を受け付けるので、Worker / DO / Daemon は「送信元 handle」を権限判定に使わない。Daemon は自分が持つ terminal handle を名乗り、相関の受け取り先としてだけ使う。
5. **tool の引き継ぎは template では不可**（F12）。新規 Bot 検知時に Daemon が `bot tools add` を適用し、`toolNameTaken` を登録済みとして扱う（F11）。

## 3. 構成（元資料を踏襲、上記の修正を反映）

```text
Muse / Pi Durable / 他の MCP Client
        │ Remote MCP (OAuth)
        ▼
Cloudflare Worker + Durable Object (SQLite) + WebSocket Hibernation
        │ WSS (device Service Token)
        ▼
Local Daemon（デバイスに 1 つ。LLM を持たない）
   ├─ WSS Client（再接続前提、heartbeat）
   ├─ Orca CLI Adapter（bot list / orchestration send / bot tools add）
   ├─ Local MCP Server（localhost。Bot からの send_message(reply_to)）
   └─ 小さな outbox（再送と重複防止。Bot が読む Inbox ではない）
        ▼
Orca Runtime（Bot の一覧・受信・実行の正本）
```

登録単位は Device。Bot は Orca から動的発見（TTL 付きキャッシュ、配送時に再解決）。Bot 用の独自 Mailbox は作らない。

## 4. 段階と完了条件（元資料 §11 を実機結果で更新）

### Phase 0（残り）
- [x] Orca のバージョン・Bot 一覧の JSON・安定 ID（F1）
- [x] 通常プロセスからの CLI 直接配送（F2, F3）
- [x] Tool 提供の単位（F5）
- [x] `--to bot:<UUID>` が通るか（名前一意に依存しないため）（F7）
- [x] 他の Bot（idle）への配送と、その起動（F8、コーディネータが実機確認）
- [ ] 実行中の Bot のターン中への配送（F3 の裏取り。他の Bot を起こすのでオーナーの了承が要る。未実施）
- [x] Daemon 相当の発信（外部プロセス）でも F4 の相関が返るか（F9: terminal handle の mailbox に `requestId` 付きで返る）
- [x] Bot を新規作成したときに tool を引き継ぐ手段（F11, F12: template は不可、`bot tools add` は name キーで `toolNameTaken` を冪等に扱える）

残り: 実行中 Bot のターン中への配送だけが未実施。Phase 1 の Worker / Daemon はこの残りに依存しない（Daemon は常に別の Bot の Home チャットへ送る。自分自身へ送るときだけ `--chat new` が要る）。

### Phase 1（Cloudflare + Remote MCP）
Worker + SQLite-backed DO を 1 つ、Tool は `list_devices` / `list_bots` / `send_message` / `list_messages` / `get_message` / `get_message_status`。Device は Service Token。Muse の Custom Connector から OAuth で接続。模擬 Daemon（Node/Go のスクリプトで可）で dispatch / ACK / reply を通す。

骨格は `worker/`（Worker + SQLite-backed DO、`src/core/*` が純関数）と `daemon/`（Node の WSS クライアント + Orca CLI アダプタ）に置いた。デプロイはしていない。ローカル検証は `npm test`（= `node --test worker/test/ daemon/test/`、96 件）。Daemon は Go 予定だったが、この環境では Go の WS 依存（`golang.org/x/net` / `gorilla/websocket`）を取得できず（モジュールキャッシュが空・オフライン）、Node 26 の global `WebSocket` で依存ゼロの最小実装にした。判断と Go 移植時の保持事項は `daemon/README.md`。

### Phase 2（Local Daemon）
Go で WSS Client + CLI Adapter + Local MCP。`bot list --json` の snapshot を送り、配送時に UUID で再解決。2 デバイス・同名 Bot の区別、Bot の削除・改名、Daemon 再起動、PC オフラインを確認。

### Phase 3（非同期受信）
Muse の `list_messages` を baseline。wake-up は capability に応じて別扱い（未確認のまま保証しない）。

**MVP 合格条件（元資料 §11）**: Muse から Device を発見し、Orca 上で追加した Bot を個別登録せずに発見して依頼を送り、Bot の標準受信機構が受け、返信が Remote 側で取得できる。VPN・Remote VPS・Orca Cloud・独自 Bot Mailbox を追加しない。

## 5. 決めていないこと（実装前に決める）
- Daemon の言語・配布・OS ごとの常駐方式（Go を想定。単一バイナリ・Windows と Linux・既存の credproxyd と同じ運用が理由。判断は `principle-choose-the-stack-on-evidence` で行う）。
- Cloudflare のアカウント・Worker 名・DO の分割・課金プラン。
- Bot に返信規約をどう周知するか（本文に書く / tool の description に書く / Bot の SOUL に書く）。
- リポジトリの置き場所（新規か、既存の個人 repo の 1 module か）。元資料は独立扱いを求めている。
