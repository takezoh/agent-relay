# protocol — Worker ↔ Daemon のワイヤ契約

Daemon（Go）と Worker の Durable Object（TypeScript）が 1 本の WebSocket で
やりとりするフレームの契約。**言語非依存**に保つ: 正はこのディレクトリの JSON
Schema と fixtures で、Go の型は `daemon/internal/wire/`、TypeScript の型と
パーサは `server/src/protocol.ts` が持つ。

置き場の判断: これは現在有効な契約（実装を拘束する）であって変更の履歴ではない
ので、`docs/design/*`（日付入りの検証記録）ではなく契約の隣に置く。設計判断の
履歴は `docs/design/` に残す。

## 版

版は `protocol/version` の 1 つの値だけ（現在 `1`）。

| 参照する側 | 揃え方 |
|---|---|
| schema | `hello.protocol` / `welcome.protocol` を `const: 1` で固定 |
| Daemon | `wire.Version`（`hello.protocol` に入る）。`TestVersionMatchesFile` が `protocol/version` と一致することを検査 |
| Worker | `server/test/protocol.spec.ts` が `protocol/version` を読み、fixture の `hello.protocol` と一致することを検査 |

版を上げるときは `protocol/version` と schema の `const` を同時に直す
（片方だけだと Go か TypeScript のテストが落ちる）。

`bots_refresh` / `bots_snapshot` / `bots_refresh_failed`（discovery, C-3）は版を持たない。
形は schema で管理し、`dispatch` だけが自分の版を運ぶ（C-8）。非互換版を拒否する方針は
未決のまま（「この契約に含めないもの」）。

## ファイル

```text
protocol/
  version                 版（1 つの整数）
  schema/*.json           JSON Schema draft 2020-12。全フレームが additionalProperties: false
  fixtures/daemon-*.json  daemon → router の実例（Worker のパーサに通す。Go も schema 検証する）
  fixtures/worker-*.json  router → daemon の実例（Go の schema テストが読み、
                          dispatch は TS の生成関数とも突き合わせる）
  README.md               この文書（版・フレーム一覧・ack の意味）
```

fixture の中身はそのままフレーム 1 つ（JSON オブジェクト）。ファイル名の
`daemon-` / `worker-` は送信側を表す。

## フレーム一覧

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

`message_id` / `request_id` は `msg_` + 16 進 12 文字以上
（`server/src/core/idempotency.ts` の `MESSAGE_ID_PATTERN`）。Daemon は受け取った
値をそのまま返す。

## messages（依頼と返信）

`messages` は 1 つの表で、**依頼（`direction: "sent"`）**と**返信（`direction: "received"`）**の
両方を持つ。返信は依頼の `reply` フィールドに埋め込まない: 返信は独立した `message_id` を
持つメッセージである（handoff §10 の `reply_received (independent message)`、C-5）。

```text
依頼 msg_A (sent)                返信 msg_B (received)          返信 msg_C (received)
  bot_id, state, attempts          reply_to = msg_A               reply_to = msg_A
  reply_to = null（依頼への返信なら msg_X）  kind = reply           kind = progress
  state: queued → dispatching       read = false                   read = false
       → delivered → reply_received
```

| 列 | 依頼（sent） | 返信（received） |
|---|---|---|
| `id` | `msg_` + 16 進 12 文字 | 同じ（router が発行する。Orca の messageId とは別） |
| `direction` | `sent` | `received` |
| `reply_to` | この依頼が返信している相手（任意） | **この返信が答える依頼の id**（必須） |
| `kind` | なし（`null`） | `reply` / `progress` / `error`（`reply` フレームの `kind`、既定 `reply`） |
| `body` | 依頼本文 | 返信本文 |
| `state` / `attempts` / `acks` | 配送の状態機械（下記） | なし（答えた依頼が持つ） |
| `read` | なし（依頼は未読にならない） | `false` で作られ、`acknowledge` で `true` |
| `orca_message_id` | CLI が返した依頼の id | 分かれば返信自身の Orca messageId |
| `created_at` / `updated_at` | 受け付けた時刻 | 受け取った時刻 |

- **1 依頼 : N 返信**。同じ `reply_to` に何通でも入る（回答・進捗・エラー）。2 通目以降が
  `illegal_transition` になることはない（旧実装は 1 依頼 1 返信だった）。
- 依頼の状態は**最初の返信**で `reply_received` になり、以降の返信では変わらない。
  `reply_received` は「少なくとも 1 通の返信が届いた」の意味で、返信の本文は持たない
  （本文は返信メッセージを `list_messages` / `get_message` で読む）。
- 返信は依頼が届いた証拠でもあるので、`unknown` / `failed` / `expired` の依頼も
  `reply_received` へ進める（`TRANSITIONS` の差分）。ただし `accepted` / `queued` は
  配送していないので返信を受けない（`illegal_transition`）。
- 依頼が見えない `request_id` の返信は `unknown_message` で捨てる（行は作らない）。
- Bot からの自発通知（`reply_to` の無い送信）は**未対応**。返信は常に既存の依頼に紐づく。

### id の解決（Worker が見るのは relay の id だけ）

Worker（router）が見るメッセージ id は **relay の `msg_…`（router が発行）だけ**である。
`dispatch.message.message_id` / `ack.message_id` / `nack.message_id` / `reply.request_id` は
すべて relay の id で、Orca の messageId は daemon の中だけで相関に使い、`reply.orca_message_id`
にだけ載る。daemon は Orca の messageId（mailbox の `payload.requestId` や Bot が `reply_to` に
渡した値）を自分の outbox で relay の id に解決してから `reply` を送る。解決できない返信は
送らず、件数だけをログに残す（黙って捨てない）。`error` フレームを受けた daemon は、名前の
ある delivery を `unknown` に落としてログに残す。ただし拒否された返信で、すでに答えた依頼の
状態（`reply_received`）は戻さない。

### `list_messages`（Remote Inbox）

既定は **Remote Inbox（Bot → Remote）**。`direction: "sent"` で従来どおり「この Device が
送った依頼」も取れる（既定の変更で見えなくなるものを残すため）。

| 引数 | 既定 | 意味 |
|---|---|---|
| `direction` | `"received"` | `received` = Inbox、`sent` = 自分が送った依頼。それ以外は `invalid_direction` |
| `unread_only` | `false` | `read = false` の返信だけ。`direction: "sent"` と併用すると `invalid_unread_only`（依頼は未読にならない） |
| `conversation` | なし | メッセージ id。そのメッセージが属するスレッド（依頼と、その依頼への全返信）に絞る。返信の id を渡しても依頼 id を渡しても同じスレッドになる。見えない id は `message_not_found` |
| `cursor` | なし | 前ページの `next_cursor`。それ以外は `invalid_cursor` |
| `bot_id` | なし | `direction: "sent"` のときだけ依頼を Bot で絞る（`received` と併用すると `invalid_bot_id`） |
| `limit` | 20（上限 100） | 1 ページの件数 |

返すのは `messages[]`（各項目は `message_id`, `direction`, `reply_to`, `kind`, `body`,
`created_at`, `read`）と `next_cursor`（続きが無ければ `null`）。依頼の項目は `kind` と
`read` が `null`（未読の概念が無い）。**配送状態は `list_messages` の項目に含めない**:
依頼の状態は `get_message_status`、1 通の全文は `get_message` で読む。

`cursor` の形式と順序:

- 形式: 不透明な文字列（base64url）。クライアントは組み立てず、返ってきた値をそのまま渡す。
- 順序: **挿入順（SQLite の rowid）昇順**。`created_at` はミリ秒精度で依頼と返信が同じ値を
  取りうるので、時刻では位置を決めない。メッセージは削除しないので位置は安定し、ページの
  境界で取りこぼしも重複も起きない。
- 不正値（別のルーターが発行した値、改変された値、数値でない値）は `invalid_cursor`（400）。
  推測して先頭から返し直すことはしない。

### `acknowledge`

`acknowledge(message_id)` は受信メッセージを `read: true` にする（handoff §5 の「Remote 側の
処理済み記録」）。

- **冪等**: 同じ `message_id` を 2 回呼んでも成功し、2 回目は何も変えない。応答は常に
  `{message_id, read: true}`。
- 認可: 既存 principal の可視範囲（現在は自分の device の行）だけ。範囲外の id、存在しない
  id は同じ `message_not_found`（404）で、存在を漏らさない。依頼の id は
  `message_not_acknowledgeable`（409）。
- 未読の正はこの `read` で、通知手段（ポーリング・wake-up）を変えても失われない。

### `get_message` / `get_message_status`

- `get_message` は 1 通の全文。受信メッセージなら `read` と `reply_to`（と `kind` /
  `from_handle`）を返し、依頼なら `state` / `attempts` / `acks` を返す。**`reply` フィールドは
  無い**（返信は別メッセージ）。
- `get_message_status` の意味は依頼メッセージに対して従来どおり（`state` / `terminal` /
  `attempts` / `acks` / `has_reply`）。`has_reply` は「返信が 1 通以上ある」。受信メッセージを
  渡すと `message_not_a_request`（409）: 配送状態を持つのは依頼だけ。

## Bot snapshot の観測時刻（`observed_at`）

Bot 一覧の snapshot は「いつ観測したか」と一緒に device 単位で保持する
（`devices.bots_observed_at`）。`observed_at` は **daemon が `orca bot list --json` を読み終えた
時刻**（daemon の時計、RFC 3339）。router の受信時刻ではない: TTL キャッシュから送られた
snapshot を「いま観測した」と偽らないため。

| 契機 | 経路 |
|---|---|
| 接続・再接続 | `hello.observed_at`。daemon は接続のたびに `bot list` を読み直す |
| 明示的な再取得要求 | `bots_refresh` → `bots_snapshot`（成功）/ `bots_refresh_failed`（失敗） |

周期更新は実装しない（未決）。必要になった時点で周期と鮮度の閾値をまとめて決める。

再取得の失敗（Orca CLI のエラー、タイムアウト）は `bots_refresh_failed` で返る。`code` は
`bot_list_failed`（CLI が非ゼロ終了・実行できない）と `cli_timeout`（時間切れ）で、`reason` は
ログ用。router は snapshot を消さずに「最後の再取得が失敗した」ことを device に残す。
**失敗した再取得は成功として扱わない**（古い snapshot を現在の一覧として返さない）。

- `observed_at` は省略できる。省略した `hello` は**観測を主張しない**ので、router は保存済みの
  Bot 一覧と `observed_at` をそのまま残す。daemon は `bot list` に失敗したとき、キャッシュが
  あればその snapshot と本当の観測時刻を付け、無ければ `observed_at` 無しで hello を送る。
  空の一覧で前の snapshot を消さないため。
- router は未来の `observed_at` を router の now に丸める（時計の進んだ daemon が snapshot を
  永久に fresh に見せないため）。
- Bot 一覧は snapshot ごとに置き換える（前回あって今回無い Bot は消える）。配送時に daemon が
  `orca bot list` を読み直して再解決するので、snapshot の古さが誤配送にはならない。

## `list_bots` の `stale` と再取得（C-3）

`list_bots` の引数は `device_id`（任意）と `refresh`（任意、既定 false）。

- `device_id` を省略すると、可視範囲のうち**接続中、または snapshot を持つ** device をすべて返す
  （現在の可視範囲は呼び出し元 device 1 つ）。指定した場合はその device だけを返し、他の device は
  `device_not_visible`（403）。
- 返すのは `bots[]`（各エントリに `device_id`, `bot_id`, `name`, `specialty`, `paused`,
  `observed_at`, `stale`）と `devices[]`（`device_id`, `name`, `platform`, `connected`,
  `connected_at`, `last_seen`, `observed_at`, `stale`, `stale_reasons`, `last_refresh_error`）。
  `devices[]` は `list_devices` と同じ形で、同じ関数から作る。`connected` と `stale` の意味が
  食い違わないようにするため（構造で一致させ、テストでも突き合わせる）。

`stale` は「この snapshot は現在の Bot 一覧ではないかもしれない」。次のいずれかで true。

| 理由（`stale_reasons`） | 条件 |
|---|---|
| `offline` | device の socket が開いていない |
| `ttl_exceeded` | `now - observed_at > RELAY_BOTS_STALE_SECONDS`（既定 900 秒 = 15 分） |
| `refresh_failed` | 最後の再取得が失敗した（`bots_refresh_failed`、またはこの呼び出しの待ちが時間切れ） |
| `never_observed` | `observed_at` が無い（一度も観測していない） |

- **`stale` は `connected` の否定ではない。** 接続中でも snapshot が TTL を超えれば stale で、
  オフラインなら必ず stale（オフラインの device を `stale: false` で返さない）。
- TTL の根拠: Bot の増減は人が行い、分単位では変わらない。router が観測するのは接続時と明示的な
  再取得のときだけなので、短い TTL では「接続中だが常に stale」になる。15 分なら作業中に作った
  Bot 程度の変化は拾え、放置された snapshot は同じセッションのうちに stale になる。
- `refresh: true` は可視範囲の接続中 device に `bots_refresh` を送り、`bots_snapshot` か
  `bots_refresh_failed` を上限 `RELAY_BOTS_REFRESH_TIMEOUT_SECONDS`（既定 5 秒）まで待って返す。
  5 秒の根拠: `orca bot list --json` は短命の子プロセス 1 回で通常 1 秒未満。daemon の CLI
  タイムアウト（`--send-timeout`、既定 120 秒）まで待つと MCP 呼び出しが実用上固まる。
- 待ちが時間切れのときは `stale: true`（`stale_reasons` に `refresh_failed`、
  `last_refresh_error` に `refresh_timeout: ...`）を返す。応答にだけ出る一時的な code は
  `refresh_timeout`（待ちの上限超過）、`socket_send_failed`（要求を書けなかった）、
  `device_offline`（送る直前に socket が閉じた）。時間切れと送信失敗は**保存しない**: 遅れて届いた
  `bots_snapshot` は保存され、次の呼び出しは新しい `observed_at` を返す。待ちを諦めても観測は
  失われない。
- 再取得の失敗（`bots_refresh_failed`）は device に残す。次に観測が成功するまで `stale: true`。
- 固定しているテスト: `server/test/discovery.spec.ts` の「never reports an offline device's
  snapshot as fresh (C-3)」「reports stale when the re-read fails, and remembers the failure」
  「answers stale when the re-read does not arrive within the limit」。daemon が必ず答えることは
  Go の `TestBotsRefreshAnswersWithASnapshotOrAFailure`。

## ack の `stage`（3 段階のうち Daemon と Orca）

ACK は 3 段階を区別する。Router 受付は `send_message` の応答（＝行の永続化）で
フレームではない。Daemon が送るのは残り 2 つで、`stage` は必須。

| stage | 何を意味するか | router 側の状態 |
|---|---|---|
| `daemon` | Daemon が dispatch を受け取り、この試行を始めた。まだ CLI を実行していない | `dispatching` のまま（`acks.daemon_at` を記録） |
| `orca` | `orca orchestration send` が messageId を返した＝Bot がメッセージを持った。Bot の処理完了ではない | `delivered`（`orca_message_id` と `acks.orca_at` を記録） |

- 順序: 同一ソケットで `stage=daemon` → `stage=orca`。`stage=daemon` は CLI 実行前、
  `stage=orca` は CLI の結果受領後。`daemon` の後の `daemon`、`orca` の後の
  `daemon` は router が不正遷移として `error`（`illegal_transition`）にする。
- `stage=daemon` を送れなかった場合（ソケット断）: Daemon は CLI を実行せず、その
  試行を中止する（同じメッセージを二重に送らない）。Worker 側の行は
  `dispatching` のまま残る。
- CLI が即座に失敗した場合: `stage=daemon` → `nack` の順。`stage=orca` は送らない。
- Daemon の outbox への永続化は試行の最後（既存挙動）。`stage=daemon` はその前の
  受領を示す。
- `stage` が無い ack は router が `bad_frame` で捨てる。旧 Daemon はこれを送って
  いたため、実接続では全 ACK が捨てられ、Daemon は `delivered`、Worker は
  `dispatching` のまま TTL で `expired` になっていた（C-1）。

## dispatch の版と期限（C-8）

`dispatch` はフレーム直下に `protocol` と `expires_at` を持つ（`attempt` と同じ階層）。

| フィールド | 値 | 意味 |
|---|---|---|
| `protocol` | `protocol/version` と同じ値（現在 `1`） | このフレームを書いた版。schema は `const` で固定 |
| `expires_at` | RFC 3339 | メッセージの期限（`created_at` + `RELAY_TTL_SECONDS`） |

- router は `queued` の行を送るときに必ず両方を入れる（schema で必須）。期限を過ぎた行は
  送らずに `expired` にする。
- daemon は `expires_at` を過ぎたフレームで**新しい試行を始めない**。`nack`（`code` =
  `dispatch_expired`）を返し、Orca CLI を実行せず outbox にも書かない。
- ただし outbox がすでに `delivered` / `reply_received` なら、期限に関係なく `ack`
  （`stage=orca`）を繰り返す。期限は「新しい試行」にだけ効き、起きた事実の報告は止めない。
  ACK loss の再送でこの経路に入る（下の「ACK loss」）。
- `expires_at` が無い・解釈できないフレームは `invalid_frame` で nack する。後方互換は
  取らない（未デプロイで、旧フレームを送る相手がいない）。
- `protocol` は現状 daemon が値を検査せずに読むだけ（非互換を拒否する方針は未決）。
  版は `hello` / `welcome` でも突き合わせている。

## ACK loss と `dispatching` の取り残し（C-7）

`dispatch` を送ったのに `ack` も `nack` も来ない行は alarm が回収する。

- 対象: `dispatching` のまま `RELAY_ACK_TIMEOUT_SECONDS`（既定 300 秒）以上
  `updated_at` が古い行。`stage=daemon` の ack は `updated_at` を更新するので、
  時計は daemon の受領から数え直される。
- 試行が残っていれば `queued` に戻し、同じ alarm の中で再送する（`attempt` が増える）。
  上限（`RELAY_MAX_ATTEMPTS`）に達していたら `unknown` にし、`delivered` とは言わない。
- 再送は同じ `message_id` を運ぶので daemon 側は冪等（outbox の `message_id` が鍵）。
  **Orca CLI を実行した後に ack が落ちた場合も二重配送しない**: daemon は outbox に
  `delivered` の記録を持っているため、再送フレームには `ack`（`stage=orca`）だけを返し、
  CLI を実行しない。固定しているテスト: daemon 側
  `TestRedispatchAfterLostAckSendsOnceAndAcksTwice`、Worker 側
  `server/test/recovery.spec.ts` の「re-queues and re-sends a dispatching message that
  never got an ack」と「stops at RELAY_MAX_ATTEMPTS and leaves the unacked message unknown」。
- ack timeout は daemon の `--send-timeout`（既定 120 秒）より長く取る。短いと、まだ CLI を
  実行中の正当な試行を並行して再送してしまう（daemon が `in_flight` で nack するので二重配送には
  ならないが、試行回数を無駄に消費する）。
- 期限を過ぎた行は再送より先に `expired` になる（alarm は失効判定 → ACK loss 回収 →
  `queued` の再送の順）。

## 失敗の語彙（`retryable` / `unknown`）

handoff §10 の error path を Worker の状態に写したもの。

| 語彙 | Worker での表現 | 意味 |
|---|---|---|
| `retryable` | 状態 `queued` + `last_error`（独立した状態にしない） | まだ届いていないと分かっていて、再送すれば届きうる |
| `unknown` | 独立した状態 `unknown` | 送ったかどうか分からない。自動では再送しない |
| `failed` | 状態 `failed` | 送れないと確定した、または試行上限に達した |
| `expired` | 状態 `expired` | 期限（`expires_at` / TTL）を過ぎた |

`retryable` を独立状態にしない理由（1 行）: 既存実装がすでに「`queued` に戻す +
`last_error`」でこれを表していて `get_message_status` も両方を返すため、状態を足すと
`TRANSITIONS` と SQL の状態一覧が二重になるだけで新しい情報が増えない。

`unknown` を独立状態にする理由: `failed`（送れないと確定）とも `expired`（期限切れ）とも
違う「送ったか不明」を、`last_error` の文字列ではなく状態として返す必要がある。
`unknown` から出られるのは `reply_received` だけ（返信は届いた証拠であり、再送はしない）。

### `nack.code` の分類（Worker）

`nack` は `reason`（人間向け）と `code`（安定した分類）を両方持つ。Worker は `code` で
遷移を決め、`reason` は `last_error` に残すだけ。

| `code` | 語彙 | Worker の遷移 |
|---|---|---|
| `unknown_outcome` | `unknown` | `dispatching -> unknown`（再送しない） |
| `dispatch_expired` | `expired` | `dispatching -> expired`（再送しない） |
| それ以外（`in_flight` / `bot_not_found` / `bot_list_failed` / `busy` / `cli_start_failed` / `empty_body` / `invalid_frame` / `internal_error` / Orca の error code …） | `retryable` | `attempts < RELAY_MAX_ATTEMPTS` なら `queued`、上限なら `failed` |

`code` は schema で必須。無い `nack` は Worker が `bad_frame` で捨てる（分類できない
フレームを「再送可能」と推測しない）。

## Bot の `paused`（C-14）

`hello.bots[]` の `paused` は任意項目で、Worker はこれを保存して `list_bots` に返す。
**`paused` は「配送できない」ではない**: Orca は休止中の Bot でも配送のときに起動する
（設計 F8）ので、配送可否は `paused` で判断しない。呼び出し側は「いま走っているか」を
知るためだけに使う。

## `send_message` の `kind`（Local MCP）

Bot が返信に付ける `kind` は次の 3 つ。既定は `reply`。

| 値 | 意味 |
|---|---|
| `reply` | 依頼への回答（既定） |
| `progress` | 途中経過 |
| `error` | 失敗の報告 |

`answer` は Step 8 より前の綴りで、`reply` の別名として受理する（記録には `reply` で残る）。
それ以外の値は tool の `isError` にして dispatcher に渡さない（両実装が知らないラベルを
作らせない）。`kind` は `reply` フレームの `kind` に載り（任意、既定 `reply`）、router は
返信メッセージの `kind` として保存する。daemon は正規化した値（`reply` / `progress` /
`error`）だけを送り、それ以外の `kind` は router が `bad_frame` にする（C-12）。

## `--type`（`orca orchestration send`）

daemon が `orca orchestration send` に渡す `--type` は設定値
`AGENT_RELAY_SEND_TYPE`（フラグ `--send-type`、既定 `question`）。`question`（依頼）と
`handoff`（引き継ぎ）のどちらが優れているかはここでは決めない。運用で切り替えられること
だけを契約にし、dry-run の argv にも同じ値を出す。daemon は値の意味を解釈しない
（Orca に渡すだけ）。

## 両実装の突き合わせ

| 検査 | 場所 | 何を見るか |
|---|---|---|
| Go | `daemon/internal/wire/schema_test.go` | Daemon が生成する `hello` / `ack`（両 stage）/ `nack` / `reply` が `protocol/schema` に適合する。`daemon-*.json` が Go の型で往復する（未知フィールドが無い） |
| Go | `daemon/internal/wire/schema_test.go` の `TestRouterFixturesMatchSchema` / `TestDispatchFixtureCarriesVersionAndExpiry` | **`worker-*.json` を schema で検証し、`dispatch` は `wire.Inbound` で読めること**（`protocol` / `expires_at` / `attempt`） |
| Go | `daemon/internal/dispatch/dispatch_test.go` の `TestExpiredDispatchStartsNoAttempt` ほか | `worker-dispatch.json` をそのまま dispatch フレームとして使い、期限切れの拒否と idempotency を固定する |
| TypeScript | `server/test/protocol.spec.ts` | `daemon-*.json` が `parseDaemonFrame` を通り `bad_frame` にならない。stage 付き ack が読め、stage 無し ack が `bad_frame` になる |
| TypeScript | `server/test/protocol.spec.ts` の「router frames from protocol/fixtures」 | `worker-dispatch.json` と `buildDispatchFrame` の出力が一致する（Worker が送る形を 1 箸所で固定） |
| TypeScript | `server/test/protocol.spec.ts` の「reads a nack and a reply」 | `daemon-reply.json` / `daemon-reply-progress.json` が `kind` 付きで読め、未知の `kind` が `bad_frame` になる |
| TypeScript | `server/test/inbox.spec.ts` | 返信が独立メッセージになること、1 依頼 N 返信、`cursor` のページング、`unread_only` と `acknowledge` の冪等性・認可 |
| Go | `daemon/internal/dispatch/dispatch_test.go` の `TestOneRequestTakesSeveralReplies` / `TestPollRepliesRecordsAndReports` | 同じ `reply_to` に 2 通以上を記録し、それぞれが別の `reply` フレームになる（mailbox は mail id で重複を判定） |
| Go | `daemon/cmd/relayd/main_test.go` の `TestAcceptedReplyBecomesItsOwnFrame` | Local MCP `send_message` の返信が Router に届く形（同一呼び出しの再送はフレームを増やさない） |

```sh
go test -count=1 ./...
cd server && npm test && npm run typecheck
```

契約を変えるときは schema → fixtures → 両実装 → 上記 2 本の順。片側だけ直すと
どちらかが落ちる。

## この契約に含めないもの（Step 8 の別 change）

Remote principal と Device の認可分離（Phase 3。認可は現行の device principal のまま）、
非互換 protocol 版の拒否方針、Bot からの自発通知（`reply_to` の無い送信）。
いずれも schema を先に更新してから両実装を直す。

**周期更新は未決**（今は接続時と明示的な再取得のみ）。足すときは `stale` の TTL と周期の関係を
先に決め、`sayHello` 相当の定期フレームを増やすのではなく既存の `bots_refresh` を再利用する。
