# ローカルで Relay と Orca の E2E を実行する

Remote MCP クライアントからローカルの Worker に接続し、WebSocket で実 daemon に配送する。
daemon は実 Orca CLI を起動する。専用 Bot を指定した場合、Bot の通常の返答を daemon が
mailbox で取得し、Remote MCP の inbox で確認する。

## 必要な環境

- Node.js 22.12 以降、npm、Go 1.26 以降。OS と CPU に対応する Wrangler の workerd バイナリが必要。
- プロジェクトを開いた Orca ホスト。同じホストから Orca CLI の `orca bot list --json` が成功し、
  daemon から見える Bot が1件以上あること。
- 配送まで試す場合は、対象ホストの**テスト専用 Orca 環境とテスト用のモデルアカウント**、
  その環境に用意した名前が `Agent Relay E2E` の専用 Bot と、その UUID。
  テスト用 Bot はプロンプトに指定した確認用文字列を通常の Orca チャット返信として返せること。
- 配送まで試す場合は、同じ Orca ホスト上で開いた専用の送信元端末。
  テスト中はその端末を開いたままにし、端末ハンドルを送信元と返信用 mailbox に指定する。

スクリプトはリポジトリの Worker と Wrangler を `--local` で起動し、この実行専用の
stub 認証値、Worker の DB、daemon の outbox を一時ディレクトリに作る。すべての HTTP と
WebSocket のリスナーはループバックで待ち受ける。daemon の自動 tool 登録は無効にしている。
Cloudflare アカウントや実 Access トークンは不要。スクリプト終了時に子プロセスと一時状態を片付ける。

## Linux ホスト

リポジトリルートの Orca 端末で実行する。

```sh
npm --prefix server ci
node scripts/relay-orca-e2e.mjs --orca "$(command -v orca)"
```

専用環境に切り替えてから、`orca bot list --json` で専用 Bot の UUID を確認する。
配送用の端末は Orca の UI で開くか、`orca terminal create --title 'Relay E2E' --json` で作る。
開いたテスト端末で次を実行し、専用 Bot の UUID を入力する。

```sh
printf 'Test Bot UUID: '
read -r relay_test_bot
node scripts/relay-orca-e2e.mjs --orca "$(command -v orca)" \
  --test-bot "$relay_test_bot" --sender "$ORCA_TERMINAL_HANDLE"
```

## Windows ホスト

ネイティブ Windows の Orca 端末で、ネイティブ Windows の Node.js と Go を使う。
`--orca` に渡すのは Go から直接起動できる Orca CLI の実行ファイル。
デスクトップ GUI 用の実行ファイルを選ばないよう、`--version` と `bot list` の応答で確認する。

```powershell
npm.cmd --prefix server ci
$relayOrcaCli = (Get-Command orca -CommandType Application -ErrorAction Stop).Source
& $relayOrcaCli --version
& $relayOrcaCli bot list --json
node.exe scripts/relay-orca-e2e.mjs --orca $relayOrcaCli
```

配送は専用環境で実行する。Orca のテスト用 PowerShell 端末を開いたまま、次を実行する。
別の端末で実行する場合は `--sender` にテスト端末のハンドルを直接渡す。

```powershell
$relayOrcaCli = (Get-Command orca -CommandType Application -ErrorAction Stop).Source
$relayTestBot = Read-Host 'Test Bot UUID'
node.exe scripts/relay-orca-e2e.mjs --orca $relayOrcaCli `
  --test-bot $relayTestBot --sender $env:ORCA_TERMINAL_HANDLE
```

## 結果を読む

- 最初の `PASS` は、実 Worker と Remote MCP、実 daemon の WebSocket と認証付き Local MCP
  health、実 Orca CLI で取得した Bot 一覧、および未登録 UUID 宛の受付拒否を確認したことを示す。
  `STOPPED BEFORE DELIVERY` は、専用 Bot を指定していない場合の正常終了。実 Bot には送らない。
- 配送時は UUID と専用 Bot 名の両方が一致したときだけ送信する。2つ目の `PASS` は、daemon と
  Orca の ack、相関した mailbox 返信、再ポーリング後も返信が1件であることを確認したことを示す。
  同じ冪等キーでの再送は元の依頼 ID を返し、同じキーで本文を変えると拒否することも確認する。
- この手順で確認する返信経路は mailbox。Bot が Local MCP の `send_message` を呼ぶ主経路、
  Cloudflare Access の実 JWT、外部から公開した MCP への接続は検証範囲外。

orca.sbx では専用 Bot が未用意だったため、最初の `PASS` と `STOPPED BEFORE DELIVERY` まで確認した。
専用 Bot を使う配送、返信、重複抑止の実測と、Windows ホストでの実行は未確認。
