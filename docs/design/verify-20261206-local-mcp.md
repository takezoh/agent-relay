# V1 検証 — Go の Local MCP を Orca Bot から呼べるか（2026-12-06）

対象: `docs/design/design-20261206-tech-selection.md` §5 の V1。
範囲: 最小の Go MCP サーバーを 2 transport（ループバック HTTP / stdio）で立て、**Developer（自分）の Bot にだけ**登録し、Bot から 1 回ずつ呼ばせ、登録を戻すまで。検証コードは `/tmp/asr-verify/mcp-go/`（repo の外）に置き、結果だけをこの文書に残す。他の Bot への配送はしていない。

## 1. 結論

| 確かめたこと | 結果 |
|---|---|
| `github.com/modelcontextprotocol/go-sdk` v1.9.0 で MCP サーバーを書ける | **可**。`mcp.NewServer` + `mcp.AddTool[In,Out]` + `NewStreamableHTTPHandler` / `StdioTransport` で 77 行。依存は go-sdk と推移的 7 個 |
| Orca が受け付ける transport | **両方**。`orca bot tools add <url>` は HTTP を受けて `remote:true`、`orca bot tools add "<command>"` は stdio を受けて `remote:false`。どちらもエラーなしで登録できた |
| Bot からの実際の呼び出し | **両方成功**。Developer Bot が `mcp__verify_go_http__asr_verify_echo` と `mcp__verify_go_stdio__asr_verify_echo` を 1 回ずつ呼び、`where` がそれぞれ `http` / `stdio` を返した。エラーなし |
| tool の見え方 | `mcp__<サーバー名>__<tool 名>`。サーバー名の `-` は `_` に正規化される（`verify-go-http` → `verify_go_http`） |
| 後始末 | `orca bot tools rm` で 2 件削除し、`orca bot tools --bot Developer --json` が `own: []` に戻ったことを確認 |

設計 §5 V1 の問い（「Orca は stdio か HTTP か、どちらの transport を受けるか」）への答えは**どちらも受ける**。Daemon 側の選択は制約ではなく、運用（プロセスの持ち主・ポート・再起動）で選べる。

## 2. 実行環境

| 項目 | 値 |
|---|---|
| Go | go1.26.1 linux/amd64 |
| MCP SDK（Go） | `github.com/modelcontextprotocol/go-sdk` v1.9.0 |
| 推移的依存 | `google/jsonschema-go` 0.4.3、`segmentio/encoding` 0.5.4（+asm 1.1.3）、`yosida95/uritemplate/v3` 3.0.2、`golang.org/x/{oauth2 0.35.0, sync 0.20.0, sys 0.41.0, time 0.15.0}`、`golang-jwt/jwt/v5` 5.3.1 |
| バイナリ | `mcp-verify` 12,682,223 バイト（13 MB、ldflags なしの `go build`） |
| Orca CLI | このマシンの `orca`（Developer Bot は agent `pi`、`orca bot tools --bot Developer --json` が `own: []` で開始） |

導入とビルド:

```sh
mkdir -p /tmp/asr-verify/mcp-go && cd /tmp/asr-verify/mcp-go
# go.mod: module asrverify/mcpgo / go 1.26
go get github.com/modelcontextprotocol/go-sdk@v1.9.0   # -> added v1.9.0
go mod tidy && go build -o mcp-verify .
```

## 3. 作ったもの

- `main.go`（77 行）: `-transport stdio|http`、`-addr`。
  - tool は 1 個: `asr_verify_echo(text)` → `{echo, pid, where, whoami_ok}`（`where` は transport 名、`pid` は実プロセス ID）
  - HTTP: `mcp.NewStreamableHTTPHandler` を `/mcp` に載せ、`127.0.0.1:8791` で待受（ループバック限定）
  - stdio: `s.Run(ctx, &mcp.StdioTransport{})`。**ログはすべて stderr**（stdout はプロトコル専用）
- `client/main.go`（64 行）: 自分で書いた確認用クライアント（`StreamableClientTransport` / `CommandTransport`）。Orca に登録する前に、サーバー側の問題か Orca 側の問題かを切り分けるため。

自己検証（Orca を介さない）:

```
--- http:
tool: asr_verify_echo
result(isError=false): {"echo":"from-self-test-http","pid":86765,"where":"http","whoami_ok":true}
--- stdio:
tool: asr_verify_echo
result(isError=false): {"echo":"from-self-test-stdio","pid":86797,"where":"stdio","whoami_ok":true}
```

## 4. Orca への登録

`orca bot tools add --help` の usage は `orca bot tools add <url|command> [--name <name>] [--bot <name>] [--json]`（説明は「an MCP server by its URL or the command that starts it」）。`--source` というフラグも一覧に出るが、ヘルプに説明が無く、今回は指定しなくても URL / command の両方が通った。

```sh
# (a) URL source（HTTP サーバーは起動済み）
orca bot tools add --bot Developer --json --name verify-go-http "http://127.0.0.1:8791/mcp"
# -> {"ok":true,"result":{"tool":{"name":"verify-go-http","detail":"http://127.0.0.1:8791/mcp","remote":true}}}

# (b) command source（stdio を起動するコマンド）
orca bot tools add --bot Developer --json --name verify-go-stdio "/tmp/asr-verify/mcp-go/mcp-verify -transport stdio"
# -> {"ok":true,"result":{"tool":{"name":"verify-go-stdio","detail":"/tmp/asr-verify/mcp-go/mcp-verify -transport stdio","remote":false}}}
```

登録直後の一覧:

```json
{"agent":"pi","own":[
  {"name":"verify-go-http","detail":"http://127.0.0.1:8791/mcp","remote":true},
  {"name":"verify-go-stdio","detail":"/tmp/asr-verify/mcp-go/mcp-verify -transport stdio","remote":false}
],"inherited":[],"hostMcpServers":false,"problems":{}}
```

`problems` は空で、起動失敗・サインイン要求は報告されなかった（登録時の URL 到達性チェックも通過している）。

## 5. Bot からの呼び出し

送信:

```sh
orca orchestration send --from orca_session_id:4daadd2d-... \
  --to bot:Developer --chat new --type question \
  --subject "登録済み MCP tool を 1 回ずつ呼んで結果を報告してください" \
  --body-file /tmp/asr-verify/question.txt --json
# -> {"ok":true,"result":{"messageId":"msg_1283390a4c61","next":"Developer answers you by mail, ..."}}
```

依頼文: 2 つの tool をそれぞれ 1 回ずつ呼び、tool の実際の見え方・戻り値の全文・エラーの全文をそのまま報告すること、tool の追加/削除/再登録はしないこと。

応答（Developer のセッション `orca_session_id:0223783d-9c0a-491b-b075-c9d0944138b1` から `msg_7ffe2fea4702`）:

| 項目 | HTTP 側 | stdio 側 |
|---|---|---|
| Bot から見えた名前 | `mcp__verify_go_http__asr_verify_echo`（namespace `mcp__verify_go_http`） | `mcp__verify_go_stdio__asr_verify_echo`（namespace `mcp__verify_go_stdio`） |
| 戻り値 | `{"echo":"verify-go-http ping from Developer","pid":86765,"where":"http","whoami_ok":true}` | `{"echo":"verify-go-stdio ping from Developer","pid":86986,"where":"stdio","whoami_ok":true}` |
| エラー | なし（`isError` も例外も無し） | なし |

読み取れること:

- **同じ Go バイナリが 2 経路で到達した。** `pid` 86765 は私が `setsid` で起動したままにした HTTP サーバーそのもの（自己検証時と同じ PID）。stdio 側の 86986 は Orca が起動した子プロセスで、私の自己検証時の 86797 とは別。つまり stdio の tool 呼び出しごとに Orca 側がプロセスを起こしている（あるいは起動済みの子を使い回している）。
- `structuredContent` も `content[0].text` も同じ JSON を返しており、構造化出力はそのまま通る。
- Orca のツール名は `-` を `_` に正規化する。Daemon のサーバー名 / tool 名を設計するときは、この正規化後の名前で Bot に指示を書く必要がある。

## 6. 後始末

```sh
orca bot tools rm --bot Developer --json verify-go-http   # -> {"removed":"verify-go-http"}
orca bot tools rm --bot Developer --json verify-go-stdio  # -> {"removed":"verify-go-stdio"}
orca bot tools --bot Developer --json
# -> {"agent":"pi","own":[],"inherited":[],"hostMcpServers":false,"problems":{}}
```

- **元の状態（`own: []`）に戻った。**
- `rm` の直後、Orca が起動した stdio サーバーの子プロセス（PID 86986）はまだ生きていた（`pgrep -af mcp-verify` で確認）。プロセスを明示的に kill してから検証を終えた。`rm` がどこで子プロセスを reap するか（Bot の再起動時か、しないのか）は未確認。
- 依頼に `--chat new` を使ったため、**Developer に新しいチャットが 1 つ残っている**（応答元セッション `0223783d-9c0a-491b-b075-c9d0944138b1`）。検証としては最後に 1 往復しただけで、以後の登録・変更はしていない。

## 7. 詰まった点

1. **`--source` はヘルプに説明が無い。** 指定せずに URL / command を渡すだけで受理される（`remote` フラグで区別される）。実装で source を明示する必要があるかは未確認。
2. **URL source は登録時に到達性を見る。** サーバーを起動してから `add` する順序が要る（既存の `design-20261206-muse-bridge.md` F11 の観測と一致）。command source は起動も検証しないので、**コマンド文字列の誤りは登録時に気づけない**（誤っていれば Bot の最初の呼び出しで初めて失敗する）。
3. **stdio では stdout がプロトコル専用。** `fmt.Println` を 1 行でも stdout に出すと JSON-RPC が壊れる。今回は `log.SetOutput(os.Stderr)` と `fmt.Fprintln(os.Stderr, ...)` に統一した。Daemon 実装でも「stdout は MCP 専用、ログは stderr」を規約にする必要がある。
4. **tool 名の正規化。** Orca 側で `-` → `_`。Daemon が Bot に「この tool を使え」と本文で伝えるときは、正規化後の名前を書く（またはサーバー名に `-` を使わない）。
5. **プロセスの持ち主が変わる。** command source の stdio サーバーは Orca が起動する。Daemon を「Orca が起動する stdio」にするか「自分で常駐して HTTP」にするかは、プロセスの生存期間・再起動・資格情報の扱いが変わる設計判断になる（`rm` 直後に子が残っていた事実は、その判断材料）。
6. **`go get` は network 越しに取れた**（proxy.golang.org 経由）。モジュールキャッシュには v1.8.0 しか無かったため、v1.9.0 の取得にネットワークが要る点は CI の前提に入れる。

## 8. 所要時間

| 作業 | 時間 |
|---|---|
| `go get` + ビルド + 自己検証クライアント | 約 4 分 |
| Orca 登録（URL / command）と一覧確認 | 約 2 分 |
| Bot への依頼送信と応答待ち | 約 3 分（応答は数十秒） |
| 後始末と状態確認 | 約 2 分 |
| 合計（V1） | 約 11 分 |

## 9. この検証が確かめていないこと

- Bot の再起動・Orca の再起動を跨いだ登録の永続性（`~/.orca/bots/<name>/.orca/bot-tools.json` に残ることは既存文書 F11 の観測だが、今回は再起動していない）。
- Windows 上での command source（`.exe` の起動、パス・引用符の扱い）。今回は Linux のみ。
- HTTPS / リモート URL、OAuth 付き MCP、Access の Service Token を付けた呼び出し。
- 同時呼び出し・長時間実行・タイムアウト時の挙動。
- 他の Bot への配送（禁止事項のため未実施）。

## 10. 「Daemon を Go で作る」判断への影響

**支持する。** 設計 §4 の根拠のうち「MCP SDK の一次実装がある（外部連携）」が実測で裏付き、しかも **stdio / Streamable HTTP の両方が Orca から実際に呼べた**ので、後から transport を変えても登録し直すだけで済む（設計上の選択を固定しないで済む）。単一バイナリ（13 MB、runtime 不要）を `command` source として登録できることは、設計 §4 の「配布」の根拠をそのまま満たす。覆す材料は出ていない。ただし、command source を選ぶと**プロセスの持ち主が Orca になり、`tools rm` 後も子プロセスが残った**ため、常駐（WSS クライアント・heartbeat・再接続）を Daemon 側に持たせる設計とは寿命が合わない。したがって Daemon の常駐プロセスを Local MCP のサーバーにし、Orca へは**ループバック HTTP の URL source** で登録する形が、今回の観測とは最も整合する（stdio は「Orca が起動・停止する補助サーバー」向けの経路として残す）。この結論は V4（常駐形態・秘密の置き場）と組み合わせて確定する。
