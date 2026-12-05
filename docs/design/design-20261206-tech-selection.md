# 技術選定（2026-12-06）— Worker と Local Daemon

対象: `orca-remote-mcp-muse`。`principle-choose-the-stack-on-evidence`（dev-skills）に従い、**製品と実行環境の必須条件を満たす構成**を、保証と維持費・検証と修正費・実行性能・配布・外部連携・変更/監査/運用費で比べる。既存コードの有無は判断材料にしない（現在リポジトリにある JS/Node の骨格は**未合意の試作**として扱い、合意後に作り直す）。

## 1. 必須条件

### Worker（Cloudflare）
1. Cloudflare Workers + Durable Objects（SQLite-backed）で動く
2. MCP の Streamable HTTP サーバーとして動く（OAuth 2.1 のメタデータ・トークン検証を含む）
3. Cloudflare Access の Service Token / JWT を検証する
4. 状態を SQLite（DO storage）に永続化し、WebSocket Hibernation で接続を持つ
5. デプロイは `wrangler`、テストは手元で回る

### Local Daemon（デバイス側）
1. Windows と Linux で常駐する（VPN を要求しない）
2. デバイスに runtime を要求しない（可能なら単一バイナリ）
3. Orca CLI を**実行ファイル + 引数配列**で起動する（shell 連結をしない）
4. WSS クライアント（再接続・heartbeat・失効）
5. ループバック限定の Local MCP サーバー
6. OS の常駐（Windows サービス / systemd）に載る
7. 秘密（Service Token）を OS の資格情報域に置き、ログに出さない

## 2. 確認した事実（2026-12-06）

| 項目 | 結果 |
|---|---|
| Workers のテスト harness | `@cloudflare/vitest-pool-workers` 0.23.0、`miniflare` 4.20260730.0、`wrangler` 4.171.0 が存在（npm） |
| Workers の言語 | JS/TS が本流。Rust は workers-rs、Python は制限付き。**DO の SQLite API・OAuth provider・test harness の一次対応は JS/TS**（公式の `cloudflare/workers-oauth-provider` は TS） |
| MCP SDK（TS） | `@modelcontextprotocol/sdk` 1.32.2 |
| MCP SDK（Go） | `github.com/modelcontextprotocol/go-sdk` v1.9.0（2026-11-17） |
| MCP SDK（Rust） | `rmcp` 3.12.1（2026-12-02） |
| クロスビルド | Go は `GOOS=windows` で 1 コマンド（この環境で 1.8 MB の .exe を生成済み）。Rust は target 追加が必要（mingw は存在） |

## 3. Worker の比較

| 軸 | TypeScript | Rust（workers-rs） | Python |
|---|---|---|---|
| プラットフォーム適合 | 一次対応。DO SQLite・OAuth provider・vitest harness がそのまま使える | workers-rs 経由。DO SQLite と OAuth の一次対応が無く、自分で束ねる | 制限付き。DO と OAuth の一次対応が無い |
| 保証 | 型は強いが runtime 保証なし。境界（Access JWT、device token、MCP 入力）で parse が必要 | 最も強い（Option/Result/enum） | 弱い |
| 検証費 | `vitest-pool-workers` で DO・WebSocket・認証を実際に動かしてテストできる | workerd + 自作 harness。実機に近いテストの整備が要る | 同左 |
| 配布・運用 | 同じ（bundle を deploy） | 同じ | 同じ |
| 外部連携 | MCP / OAuth / Access の一次対応が揃う | MCP は rmcp があるが、OAuth provider 相当は自作 | 不足 |
| 変更・監査費 | 最小 | 増える | 増える |

**決定: TypeScript。** 根拠は「プラットフォームと認証の一次対応（外部連携）」「テスト harness が実物に近い（検証費）」。Rust の保証優位は、DO SQLite・OAuth provider・harness を自作する費用に見合わない。反証条件: 認可ロジックが複雑化して型で不正状態を排除する必要が支配的になったら再検討。試作の JS は合意後に TypeScript へ移す（境界の parse を必須にする）。

## 4. Local Daemon の比較

| 軸 | Go | Rust | TypeScript（Node / SEA） |
|---|---|---|---|
| 保証 | 型はあるが nil・エラー値は残る。`-race` で並行を実行時検出 | 最も強い（所有権・enum・Result） | 型は runtime 保証なし |
| 維持費 | 低い（stdlib + 少数の依存） | 高い（async/lifetime、TLS・WS の選択） | 中（依存が多い） |
| 検証費 | `testing` + `-race`。MCP SDK v1.9.0 あり | 型で減るが、非同期デッドロックは残る | vitest 等 |
| 実行性能 | 常駐なので差は小さい（起動 1.5 ms 実測） | 同程度 | 59 ms（実測） |
| 配布 | **単一バイナリ**（Windows へ 1 コマンドでクロスビルド、実測） | 単一バイナリ（Windows は target 追加） | runtime + node_modules |
| 外部連携 | MCP SDK、WebSocket は外部依存 1 つ、TLS は stdlib | MCP SDK、tokio/rustls | MCP SDK、ws |
| 運用（常駐・秘密） | OS サービス化が容易。資格情報は自前で 0600 | 同程度 | service wrapper が要る |

**決定: Go。** 根拠は「単一バイナリでデバイスに runtime を置かない（配布）」＋「MCP SDK の一次実装がある（外部連携）」＋「常駐と CLI 起動という I/O 主体の小さな処理に対する維持費が最小」。Rust の保証優位は、async/TLS の維持費と Windows 向けクロスビルドの準備に見合わない。反証条件: メッセージ状態機械が複雑化して型で閉じたい不正状態が実際に混入したら Rust へ。

試作の Node 実装は**破棄**する（同じものの二重実装を残さない）。移植時に保持する挙動（宛先解決・送信・ACK・返信の相関）は `daemon/README.md` に残っている。

## 5. 合意前に済ませる検証（実装より先）

1. **V1: Go の Local MCP が Orca Bot から呼べるか。** 最小の Go MCP サーバーをループバックで立て、`bot tools add <command>` で自分の Bot に登録し、Bot から tool を 1 回呼ばせて戻り値を確認する（Orca は stdio か HTTP か、どちらの transport を受けるかも同時に確定）。
2. **V2: `@cloudflare/vitest-pool-workers` で DO + WebSocket Hibernation + SQLite がローカルで動くか。** wrangler を導入し、3 つのツール呼び出しと再接続を local で通す（デプロイしない）。
3. **V3: Muse 側の前提。** Custom Connector が (a) OAuth 2.1 + 動的クライアント登録を使えるか、(b) Access の Service Token ヘッダを送れるか。これは Muse のアカウントが要るので、オーナーの確認または実機でしか決まらない。
4. **V4: Daemon の常駐形態。** Windows で単一バイナリをサービスとして動かす方法（タスクスケジューラ / サービス）と、秘密の置き場（DPAPI / 資格情報マネージャ）を実機で確認する。

V1・V2 はこの環境で実施できる。V3・V4 はオーナーの環境が要る。

## 6. この文書の位置づけ

合意が取れるまで実装を凍結する。合意後は、V1・V2 の結果を反映してから Worker（TypeScript）と Daemon（Go）を作り直す。
