# Private handoffs

Each handoff accepts one final batch of named text or binary entries. Anyone holding the write link can submit the batch without signing in. The relay owner opens the read link through the owner-only Access application. The MCP client that allocated the handoff can check its state.

## Use a handoff

1. Call `allocate_handoff` with `expires_in_seconds` from Muse, Duet, Dots, an authenticated generic MCP client, or the ToolSmith `agent_relay_handoff` connector. The tool returns `id`, `expires_at`, `write_url` and `read_url`.
2. Share the write link only with the intended submitter. Treat it as a credential and keep it out of logs. Share the read link with the relay owner.
3. Open the write page, add named text or file entries, and submit the whole batch. The page removes the URL fragment after loading and keeps it in memory for retry. After a refresh, reopen the original link. The relay owner signs in to display text or download files from the read page.
4. Call get_handoff_status with the ID from the same authenticated identity and logical Agent that allocated it. The response contains pending, submitted or expired. It can return unavailable after metadata cleanup. Status exposes submission state and polling can reveal submission timing.

To submit over HTTP, remove the fragment from `write_url` and pass its value in the `x-handoff-write-token` request header. POST an `application/json` array to the same write path the form uses. The dummy body below contains text and three binary bytes.

```json
[
  {"key":"note","type":"text","value":"Example"},
  {"key":"file","type":"binary","value":"AP+A"}
]
```

The batch limit is 1 MiB of JSON, 1–32 entries and at most 128 UTF-16 code units per key. Keys must be unique. Binary values use canonical padded Base64. A successful first submission returns 201. A retry with the same keys, value types and values returns 200, regardless of input order. A different valid batch returns 409 after finalization. Retry the same batch after an ambiguous outcome. Upload failures can be retried before expiry. Allocation retries may create another ID. The MCP status tool returns only state.

## Configure an environment

The Windows `cf` deployment uses `server/cloudflare.config.ts`. Test bindings point to local workerd.

- Use an exact HTTPS origin in HANDOFF_ORIGIN. Set ACCESS_AUD_HUMAN to the audience of the human Access application covering /handoff/read/* on that origin. Keep the existing generic MCP, device, Muse, Duet and Dots audiences distinct from it. Device approvals are served by the separate [Agent Auth](https://github.com/takezoh/agent-auth) Worker and have their own origin, audience and rollback. Keep the write paths and static handoff assets accessible to unauthenticated browsers. Confirm that aliases or alternate hosts cannot serve handoffs.
- Limit the human Access application to the sole owner. The Worker verifies the issuer, signature, expiry, exclusive application audience and human identity. Keep human credentials out of MCP clients. Legacy allocations retain their original stored subject restriction until expiry.
- In production, use `--mode handoffs-toolsmith` and register the ToolSmith stdio connector backed by its dedicated Service Token. The Worker reserves that credential for the two Handoff tools at `/device/handoff/mcp`. It denies the credential on the shared WebSocket route. See the production record for the compatible recovery mode.
- Retain the SQLite Durable Object binding `HANDOFFS` and the dedicated private R2 binding `HANDOFF_BUCKET`. Keep public bucket access, R2 public URLs, custom bucket domains and presigned read URLs disabled.

```toml
[[durable_objects.bindings]]
name = "HANDOFFS"
class_name = "Handoff"

[[migrations]]
tag = "<next unique migration tag>"
new_sqlite_classes = ["Handoff"]

[[r2_buckets]]
binding = "HANDOFF_BUCKET"
bucket_name = "<private handoff bucket>"
```

- Set an R2 Lifecycle expiration rule on the dedicated bucket for objects eight days after upload. The maximum allocation lifetime is seven days. The rule provides a backstop for missed cleanup and late writes. Apply lifecycle through the environment's infrastructure tooling or console and verify the applied coverage. [R2 Lifecycle](https://developers.cloudflare.com/r2/buckets/object-lifecycles/)
- Review Workers invocation logs, Access and R2 data access logs, tracing, MCP client logs and infrastructure logs before enabling the feature. The application emits no handoff payload logs, uses an opaque R2 key and puts the write secret in a URL fragment and dedicated request header. Disable or redact request headers and avoid logging tool responses that contain write links. The MCP caller will necessarily receive the write link. R2 operators with bucket access can see stored submissions.
- Put rate limits on allocation and upload at the deployment edge, and choose acceptable R2 costs. The app limits request size and concurrent uploads per ID. This does not impose an account-wide quota, verify a submitter's identity, or scan files.

## Costs and rollback

R2 Standard includes 10 GB-month of storage, 1 million Class A requests and 10 million Class B requests per month. Above the allowance, PUT requests are $4.50 per million and HEAD/GET requests are $0.36 per million. Cloudflare lists $0.0185/GB-month for new subscriptions from January 1, 2027. Egress is free. For example, 1,000 maximum-size submissions retained for seven days consume roughly 0.25 GB-month, 1,000 PUTs before retries, and about 6,000 HEAD/GET requests if each is polled five times and read once. This fits the included R2 allowance before other account usage. Budget separately for Workers, SQLite DO requests and storage, and Access users under the account's plan. Each ID can trigger about 61 cleanup alarms over an hour, even if the first deletion succeeds. [R2 pricing](https://developers.cloudflare.com/r2/pricing/) [Durable Objects pricing](https://developers.cloudflare.com/durable-objects/platform/pricing/)

Before applying the migration, record the deployed version and prepare a version that preserves the dedicated MCP behavior, the Handoff class, the bucket binding and cleanup alarms. Keep HANDOFF_ORIGIN unset in the first production version with the new class, then enable after Access and R2 setup and approval. Roll back to that migration-compatible version or use a forward fix. Turning the feature off makes existing links unavailable, while alarms can still clean up the bound bucket. A graceful drain that stops only allocations while keeping links usable requires a separate allocation control. Cloudflare can block rollback across a DO class lifecycle change. Code rollback does not remove Access settings, R2 objects, DO metadata, PITR history, or downloaded copies. Keep the bucket private and leave Lifecycle active while data expires. [Workers rollback](https://developers.cloudflare.com/workers/versions-and-deployments/rollbacks/)

A rollback to a Worker from before owner-only allocations makes links issued under the new policy unreadable on that Worker. Their storage and expiry stay intact. A forward fix using the same policy can restore reads before expiry.

## Expiry and verification

The DO records an absolute expiry for all entries. It authorizes reads before serving the object, and repeat reads are denied after expiry. A download already started may continue past that time. The batch is stored as a single immutable conditional R2 write. Confirmed writes can be read as a whole. The DO alarm deletes the object, retries on storage failure and sweeps the same key for at least an hour after expiry to collect late writes. Lifecycle covers residual objects. Logical expiry is independent of physical deletion timing. Confirm retention and deletion obligations for DO metadata and PITR separately. [R2 consistency](https://developers.cloudflare.com/r2/reference/consistency/) [DO Alarms](https://developers.cloudflare.com/durable-objects/api/alarms/)

Run `npm run typecheck` and `npm test` from `server`. Tests use generated credentials and the real local Worker, SQLite DO and R2 bindings. For production verification, check tool discovery, both write inputs, the owner's read, rejection of machine and MCP credentials, the Access audience, origin and bucket privacy, and expiry cleanup. Check Lifecycle behavior separately.
