# Deploying binary attachments

A full-file GET performs one R2 read per chunk plus one router subrequest. Supporting all 4,096 chunks in a single GET requires sufficient subrequest quota. Check the account plan and any per-Worker override during rollout. [Workers limits](https://developers.cloudflare.com/workers/platform/limits/#subrequests)

The Worker and relayd must both support the transfer operations. Upgrade receivers before allowing attachment sends. Older daemons acknowledge mail without saving its attachments.

## Cloudflare changes for rollout

1. Provision the private R2 bucket `agent-relay-attachments` and apply an object expiry rule of nine days for prefix `transfers/`. The Worker uses the `RELAY_BLOBS` binding in `server/wrangler.toml`.
2. Set `RELAY_PUBLIC_ORIGIN` to the externally reachable HTTPS Worker origin. Keep `/cap/transfers/*` reachable outside Access. Verify a GET with a validly shaped transfer ID but no credentials returns Worker JSON and HTTP 401. Preserve Access on the existing device and MCP paths.
3. Review zone rate limiting for `/cap/*`. Allow legitimate concurrent chunk requests. Inspect zone and account Logpush configuration and Worker invocation log settings before enabling traffic. Exclude Authorization and tool responses containing capabilities. Logpush HTTP header collection depends on per-zone custom fields. [Cloudflare custom fields](https://developers.cloudflare.com/logs/logpush/logpush-job/custom-fields/)
4. Deploy the Worker with the existing SQLite-backed MessageRouter class. At startup it creates `transfers`, `transfer_chunks`, `relay_keys` and an index on message ID. Protocol v1 changed the message and transfer shape, so the first start after this change drops `relay_messages`, `relay_message_reads`, `relay_read_positions`, `transfers` and `transfer_chunks` and recreates them empty (7 days of messages, read positions and in-flight attachments go). No Durable Object namespace migration is required. On first use the object generates its signing key. Keep the same namespace across upgrades.
5. Deploy relayd with its state directory on a persistent volume. Confirm an authenticated Local MCP agent can upload via its registered host, receive the attachment in Orca, and obtain a local copy after acknowledgement. Use a disposable attachment and check that the server copy becomes inaccessible once acknowledged.

## Local verification

From `server/`, run `npm test` for the Worker and R2 integration suite, and `npm run test:curl` for actual concurrent uploads and a resumed whole-file download against local Wrangler. Set `RELAY_TEST_PORT` to choose a free loopback port. From the repository root, run `go test ./...` for relayd and Local MCP.

## Using attachments

Call `begin_transfer` with the name and byte count. Split the file at the returned chunk size. Set `CAP` from `upload.capability` and substitute the zero-based index in `upload.url`. The same capability covers every chunk, so the chunks go up in parallel:

```sh
curl -fsS -T part.0000 -H "Authorization: Bearer $CAP" "$CHUNK_URL"
```

The upload is chunk by chunk and each chunk is independent: a chunk that did not arrive is simply sent again, and re-sending an index replaces its bytes. After a pause, `transfer_status` returns `chunks_present` and `chunks_missing`; resume at the missing indexes and call `complete_transfer` once none is left.

Pass the transfer ID in the array `attachments` on `send_message`. A transfer belongs to the sender that created it, an Agent or the device itself; only that sender may attach it, and only the recipient may download it. Downloads are chunk by chunk too and do not wait for the upload to finish: the recipient asks `list_attachments` (or `transfer_status` for one transfer) for `chunks_present` and fetches those chunks in parallel from the `download` descriptor. A chunk that has not arrived answers `chunk_not_ready` 409, so it is fetched on a later pass. An interrupted chunk or whole-file transfer resumes with `curl -C -`. A whole-file GET and `download.file_url` exist only once every chunk is present (`download.complete`); the chunk template works throughout.

A downloader that speaks only HTTP asks for the manifest instead of bytes: `GET /cap/transfers/<id>` with `Accept: application/json` and the download capability returns `{state, chunk_size, chunk_count, chunks_present}` even while the upload runs.

```sh
curl -fS -C - -o received.bin -H "Authorization: Bearer $CAP" "$FILE_URL"
```

Fetch attachments before advancing the recipient's read position. relayd downloads and verifies the chunks before Orca delivery and names the saved file. A sandbox agent can call Local MCP `transfer_status` and use the returned `local_download.file_url` with `Authorization: Bearer <local_download.capability>`; this copy expires seven days after the message was created. The Muse device names `list_attachments`, which returns the descriptor for the chunks. A device that does not fetch an attachment delivers the message with its transfer id instead.

Object keys include an upload attempt ID. This lets two simultaneous PUTs to one index publish exactly the bytes whose hash is recorded, and prevents a late upload from recreating a readable chunk after deletion. Cleanup removes replaced objects and closed transfers. The lifecycle rule catches interrupted writes with no database reference.
