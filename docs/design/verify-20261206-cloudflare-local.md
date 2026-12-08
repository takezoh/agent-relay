# V2: Verify Cloudflare locally (2026-12-06)

This records V2 from §5 of `docs/design/design-20261206-tech-selection.md`. The tests were local. They did not deploy, create Cloudflare resources, or issue Service Tokens. The verification code lived outside the repository at `/tmp/asr-verify/cf/`.

## 1. Results

| Check | Result |
|---|---|
| Run a DO with SQLite locally in `@cloudflare/vitest-pool-workers` | A row persisted in DO storage and was readable in a separate call and after eviction. |
| WebSocket Hibernation API (`ctx.acceptWebSocket` and `serializeAttachment`) | `evictDurableObject(stub, {webSockets:"hibernate"})` evicted the instance while keeping the socket open. The next send from the same client socket ran the new DO handler with its attachment restored. |
| Persist `idempotency_key` deduplication | `ON CONFLICT DO NOTHING` retained the duplicate decision across eviction. The second and third calls returned `duplicate: true` and left one row. |
| Start real workerd with `wrangler dev --local` | No account or login required. Restarting the process kept the DO SQLite file in `.wrangler/state/v3/do/` and restored messages, deduplication, and WebSocket event history. |
| Test duration | `npx vitest run` consistently ran four tests in 0.7 seconds, or 2.2–2.4 seconds including process startup. |

`evictDurableObject` in `vitest-pool-workers` 0.23.0 let the test evict the instance and resume a hibernated socket. This supports the test fidelity assumption in design §3.

## 2. Environment and versions

| Item | Value |
|---|---|
| Node / npm | v26.14.0 / 11.21.3 |
| Top-level `wrangler` | 4.171.0 |
| `@cloudflare/vitest-pool-workers` | 0.23.0, deprecated and renamed to `@cloudflare/vitest-plugin` (latest on npm: 1.10.3) |
| `vitest` | 4.1.12, installed automatically as a pool-workers peer |
| workerd | 1.20260815.1 through miniflare 5.20260815.0-alpha bundled with pool-workers, and 1.20261201.1 through top-level Wrangler 4.171.0 |
| miniflare | 5.20260815.0-alpha bundled with pool-workers, and 5.20261201.0-beta bundled with Wrangler 4.171.0 |

Install locally.

```sh
mkdir -p /tmp/asr-verify/cf && cd /tmp/asr-verify/cf
npm init -y
npm install --no-fund --no-audit wrangler@4 @cloudflare/vitest-pool-workers
# -> added 138 packages in 11s
```

## 3. Verification files

- `wrangler.jsonc` sets `main: src/worker.ts`, `migrations: [{tag:"v1", new_sqlite_classes:["Session"]}]`, and the `SESSION` DO binding.
- `src/worker.ts` defines `Session` with `extends DurableObject`.
  - SQLite tables are `messages(seq, idem_key UNIQUE, text, ts)` and `ws_events(seq, kind, detail, ts)`. Run `CREATE TABLE IF NOT EXISTS` in `ctx.blockConcurrencyWhile`.
  - For WebSockets, use `ctx.acceptWebSocket(server)`, `server.serializeAttachment({room, joinedAt})`, `webSocketMessage`, `webSocketClose`, and `webSocketError`.
  - Deduplicate with `INSERT ... ON CONFLICT(idem_key) DO NOTHING RETURNING seq`. Check whether it returned a row.
- `test/do.spec.ts` covers storage round trips, hibernated socket resumption after eviction, close and reconnect, and idempotency across eviction.
- `dev-client.mjs` and `run-dev.sh` start `wrangler dev --local` twice to verify persistence across a restart.
- `vitest.config.ts` uses this configuration.

```ts
import { defineConfig } from "vitest/config";
import { cloudflareTest } from "@cloudflare/vitest-pool-workers";

export default defineConfig({
  plugins: [cloudflareTest({ wrangler: { configPath: "./wrangler.jsonc" } })],
});
```

## 4. Commands and results

### 4.1 Local Vitest run

```sh
cd /tmp/asr-verify/cf && npx vitest run --reporter=verbose
```

```
 ✓ test/do.spec.ts > Durable Object storage (SQLite-backed) > persists one message and reads it back from a separate call 20ms
 ✓ test/do.spec.ts > WebSocket Hibernation API > accepts a connection, echoes, and resumes the same socket after eviction 13ms
 ✓ test/do.spec.ts > WebSocket Hibernation API > keeps state after an explicit close and re-connect 220ms
 ✓ test/do.spec.ts > idempotency_key deduplication > stores the first key once and reports duplicates, across an eviction 16ms

 Test Files  1 passed (1)
      Tests  4 passed (4)
   Duration  709ms
real    0m2.361s
```

1. **Storage.** `POST /room/storage/message {idem_key:"k1", text:"hello"}` returned `{stored:true,duplicate:false,count:1}`. `GET /room/storage/messages` returned one row with the same content before and after `evictDurableObject(stub)`.
2. **Resume after hibernation.** `SELF.fetch(..., {headers:{Upgrade:"websocket"}})` returned 101 and `res.webSocket`. `runInDurableObject` showed `state.getWebSockets().length === 1`. Sending returned `{echo:"first", room, joinedAt, events:1}`. After `evictDurableObject(stub, {webSockets:"hibernate"})`, the socket count remained one. Sending from the same client socket returned `{echo:"second", events:2}` with the same `joinedAt`, showing the attachment and pre-eviction event survived.
3. **Close and reconnect.** Closing yielded `sockets === 0`. After `evictDurableObject(stub, {webSockets:"close"})`, reconnecting and sending returned `events:3` for message, close, and message.
4. **Idempotency.** Three POSTs used the same key. The first returned `stored:true`. The second and the third, after eviction, returned `duplicate:true`. The sole remaining row kept the first text.

### 4.2 Persistence across workerd restart

```sh
cd /tmp/asr-verify/cf && ./run-dev.sh   # Start, write, stop, restart, and read
```

```
== start 1
ready after 4 polls
POST /message -> {"stored":true,"duplicate":false,"count":1}
WS echo -> {"echo":"live","room":"restart","joinedAt":1796490305377,"events":1}
== start 2 (after restart)
GET /messages -> [{"seq":1,"idem_key":"across-restart","text":"persisted"}]
GET /stats -> {"messages":1,"events":2,"sockets":0}
POST same idem_key -> {"stored":false,"duplicate":true,"count":1}
real    0m9.340s
```

`find .wrangler -name "*.sqlite"` confirmed the DO state in `.wrangler/state/v3/do/asr-verify-cf-Session/<hash>.sqlite`. A process restart preserved the same state as an eviction.

## 5. Implementation pitfalls

1. **Package rename.** `@cloudflare/vitest-pool-workers@0.23.0` is deprecated in favor of `@cloudflare/vitest-plugin` 1.10.3. Installation warns and suggests `npx @cloudflare/codemods vitest:pool-workers-to-vitest-plugin`. The older package cited in design §2 exists, but use the new package name when adopting it.
2. **Old APIs unavailable.** Version 0.23.0 omits `@cloudflare/vitest-pool-workers/config` and its `defineWorkersConfig` and `test.poolOptions.workers` setup, yielding `Missing "./config" specifier`. Pass `cloudflareTest()` as a Vite plugin. It sets the pool through `configureVitest`. The schema supports `main, remoteBindings, verbose, additionalExports, miniflare, wrangler` and no longer includes `isolatedStorage`.
3. **Load the config as ESM.** Without `"type": "module"` in `package.json`, loading fails with `This package is ESM only but it was tried to load by require`.
4. **The bundled workerd caps `compatibility_date`.** Pool-workers bundles 1.20260815.1 and rejects `compatibility_date: 2026-12-01` with `newest date supported by this server binary is "2026-08-22"`. Changing the date to `2026-08-22` worked. Top-level Wrangler 4.171.0 bundles workerd 1.20261201.1, while tests use the pool's version.
5. **Use returned rows for deduplication.** `rowsWritten` returned 1 even when `INSERT OR IGNORE` skipped the duplicate, so the second attempt also reported `stored:true`. Checking the returned row count from `ON CONFLICT DO NOTHING RETURNING seq` worked. Use RETURNING or `changes()` to check this in the implementation.
6. **npm 11 install script restrictions.** `allowScripts` did not approve the `workerd` and `esbuild` postinstall scripts, so npm skipped them. Workerd still ran because `@cloudflare/workerd-linux-64` supplies its binary. Check whether CI needs `npm install-scripts approve`.
7. **`pkill -f` can kill the verification shell.** The stop pattern matched the script's own command line and exited with 143. The fix saved the group ID from a `setsid` launch and used `kill -TERM -$pgid`. This diagnosis took a few minutes.

## 6. Elapsed time

| Work | Time |
|---|---|
| npm install | 11 seconds |
| Write the Worker, DO, and tests | About 8 minutes |
| Diagnose API rename, ESM, compatibility date, and `rowsWritten` | About 5 minutes |
| Write and run the `wrangler dev` restart test | About 4 minutes |
| Total (V2) | About 20 minutes |

## 7. Untested behavior

- Deployment with `wrangler deploy` and DO, SQLite, and hibernation behavior in Cloudflare. Deployment was out of scope.
- Cloudflare Access Service Token and JWT verification, and live OAuth 2.1 metadata and token validation with `workers-oauth-provider`.
- Production eviction timing. The local test triggered eviction through `evictDurableObject`.
- Multiple DOs, sharding, alarms, and `storage.sync()`.
- CI execution. Tests ran locally.

## 8. Effect on the TypeScript decision

The test supports two of the three TypeScript integration claims in design §3: DO SQLite and realistic test tooling. A subsecond test without a deployment verifies socket continuity across hibernation and persistent deduplication. Rust or Python would require custom tooling to give the same guarantees. The results do not call for revisiting the language choice.

Pin `@cloudflare/vitest-plugin` or a specific pool-workers version, check the test workerd's maximum `compatibility_date` in CI, and base deduplication on RETURNING. OAuth and Access remain unverified. That part of §3 still relies on the documented official implementation.
