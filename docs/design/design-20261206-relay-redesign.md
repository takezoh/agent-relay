# Agent Relay の再設計（2026-12-06）

オーナーの指示: 「実装の構造化は、現状の実装を維持することを重視しなくて良い。必要に応じて全面再設計してよい」。
対象: daemon（Go）と、daemon ↔ Orca の境界。Worker（Cloudflare）と `protocol/` は契約として概ね妥当なので、必要な範囲だけ直す。

## 1. これまでの失敗から見た弱点

実機で詰まったのは、ほぼすべて **Orca CLI / Orca の mailbox の性質に daemon が密結合していたこと**だった。

| 症状 | 原因（実測） |
|---|---|
| `no_active_sender_terminal` | Orca CLI は「送信元 terminal か session」を要求する |
| `consumer_fenced` | daemon が Orca のエージェントセッション環境を継承すると、`--from` が別 caller と判定される |
| `--on <host>` 必須 | 配送先 Bot が別 computer（`orca.sbx`）に居る。`--to bot:<uuid>` だけでは届かない |
| 返信が届かない | 返信は「Bot の通常応答」で来る。読むには terminal handle の mailbox をポーリングする必要がある |
| terminal-only mailbox の警告 | 端末を閉じると配送が保証されない（常設に使えない） |

つまり **「送る」「返信を受ける」の両方が、Orca CLI の実行文脈（terminal・session・mailbox）に依存**している。ここを daemon の中心に置いたのが設計の誤り。

## 2. 目標構造

```text
MCP クライアント (Muse 等)
      │ Remote MCP (Access で認証)
      ▼
Worker + DO (protocol/: フレーム契約)   ← ここは現行を維持
      │ WSS（device: Access Service Token）
      ▼
daemon
  ┌───────────────────────────────────────────────┐
  │ relay.Engine（純粋な状態機械。port だけに依存） │
  └───────────────────────────────────────────────┘
        │ DeliveryPort            │ ReplyPort              │ StatePort / Clock
        ▼                         ▼                        ▼
  OrcaCliAdapter            McpToolReply              file store（outbox）
  （Orca の流儀を全部吸収）   （Bot が tool で返す）       ＋ mailbox フォールバック
```

### 2.1 DeliveryPort（送る）

- 契約: `Deliver(ctx, Delivery) (Receipt, error)`。`Delivery` は relay の message id・宛先（device/bot）・本文だけで、**Orca 固有の値を持たない**。
- `OrcaCliAdapter` が Orca 固有のすべてを吸収する:
  - `--from`（terminal handle）と、`--sanitize-orca-env` 指定時の実行環境のサニタイズ（`ORCA_AGENT_SESSION_ID` などの継承を落とす）
  - `--on <host>` の解決（`bot list` から引く → 無ければ拒否文から 1 回だけ学習）
  - 失敗の分類（`no_active_sender_terminal` / `consumer_fenced` / `--on` 必須 / タイムアウト）
- **この吸収の中身を fake で固定する**（下記 2.4）。

### 2.2 ReplyPort（返信を受ける）— 主従を逆にする

現行は「mailbox ポーリングが主、MCP tool が従」。**逆にする**。

- **主**: Bot が daemon の Local MCP tool `send_message` で返す（`reply_to`）。→ terminal も mailbox も不要で、常設に耐える。
  - そのために daemon は対象 Bot に tool を登録する（`bot tools add`、冪等）。登録は daemon の責任で行い、失敗時は警告して次の snapshot で再試行する。登録結果は Bot 設定に対するもので、tool は登録後に開始した Bot セッションで有効になる。配送先のセッション選択は既存の配送規則に従う。
- **従**: mailbox ポーリングは「tool を持てない Bot」「tool 登録ができない環境」のフォールバック。tool がまだ見えない既存セッションの返信にも使える。`--orca-mailbox` を指定したときだけ polling する。
- どちらで返信を受けたか（`via: mcp_tool | mailbox`）を message に記録する。

### 2.3 状態と冪等

- `relay.Engine` は状態機械（`accepted → queued → dispatching → delivered → reply_received`、失敗は `failed` / `expired` / `unknown`）だけを持つ。port を持たない純粋関数。
- 再送・重複は message id と idempotency key で決着（Worker 側と同じ規則）。

### 2.4 テスト（ローカルで完結させる）

- **Orca CLI の流儀**を fake で固定: `OrcaCliFake` が `no_active_sender_terminal` / `consumer_fenced` / `--on` 必須 / terminal-only mailbox を再現し、adapter がそれぞれ正しく回復する（サニタイズ・再試行 1 回・host 学習）ことをテストする。
- **返信経路**を fake で固定: MCP tool 経由（主）と mailbox 経由（従）の両方で inbox に載り、同じ message が二重に載らないこと。
- 実機でしか確認できないのは、Access の実 JWT と Muse の Connector だけ、という状態を保つ。

## 3. 移行順（小さく、各段でテストが緑）

1. `DeliveryPort` / `ReplyPort` を宣言し、`OrcaCliAdapter` に現行の Orca 流儀を全部寄せる（挙動は変えない）。
2. Orca CLI の失敗モードを fake で再現するテストを追加（`consumer_fenced` のサニタイズ、`--on` 学習、timeout）。
3. 返信の主従を逆にする（tool 登録を daemon の責任にし、mailbox は `--orca-mailbox` 指定時だけ）。
4. 送信元の `--orca-from` と mailbox の `--orca-mailbox` を独立に設定する。
5. README を「常設の推奨構成（tool 返信）」に合わせる。

## 4. 現行から変えないもの

- `protocol/` のフレーム契約と Worker の状態（`queued → dispatching → delivered`、inbox、冪等）
- Worker の Access 認可（`ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP`、`RELAY_MCP_ADMINS`）
- Device の登録単位（PC ごと 1 daemon）と、Bot を Orca から動的発見する方針
