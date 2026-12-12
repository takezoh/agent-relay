# Deploying binary attachments

A full-file GET performs one R2 read per chunk plus one router subrequest. Supporting all 4,096 chunks in a single GET requires sufficient subrequest quota. Check the account plan and any per-Worker override during rollout. [Workers limits](https://developers.cloudflare.com/workers/platform/limits/#subrequests)

The Worker and relayd must both support the transfer operations. Upgrade receivers before allowing attachment sends. Older daemons acknowledge mail without saving its attachments.

## Cloudflare changes for rollout

1. Provision the private R2 bucket `agent-relay-attachments` and apply an object expiry rule of nine days for prefix `transfers/`. The Worker uses the `RELAY_BLOBS` binding in `server/wrangler.toml`.
2. Set `RELAY_PUBLIC_ORIGIN` to the externally reachable HTTPS Worker origin. Keep `/cap/transfers/*` reachable outside Access. Verify a GET with a validly shaped transfer ID but no credentials returns Worker JSON and HTTP 401. Preserve Access on the existing device and MCP paths.
3. Review zone rate limiting for `/cap/*`. Allow legitimate concurrent chunk requests. Inspect zone and account Logpush configuration and Worker invocation log settings before enabling traffic. Exclude Authorization and tool responses containing capabilities. Logpush HTTP header collection depends on per-zone custom fields. [Cloudflare custom fields](https://developers.cloudflare.com/logs/logpush/logpush-job/custom-fields/)
4. Deploy the Worker with the existing SQLite-backed MessageRouter class. At startup it creates `transfers`, `transfer_chunks`, `relay_keys` and an index on message ID. No Durable Object namespace migration or existing message rewrite is required. On first use the object generates its signing key. Keep the same namespace across upgrades.
5. Deploy relayd with its state directory on a persistent volume. Confirm an authenticated Local MCP agent can upload via its registered host, receive the attachment in Orca, and obtain a local copy after acknowledgement. Use a disposable attachment and check that the server copy becomes inaccessible once acknowledged.

## Local verification

From `server/`, run `npm test` for the Worker and R2 integration suite, and `npm run test:curl` for actual concurrent uploads and a resumed whole-file download against local Wrangler. Set `RELAY_TEST_PORT` to choose a free loopback port. From the repository root, run `go test ./...` for relayd and Local MCP.

## Using attachments

Call `begin_transfer` with the name and byte count. Split the file at the returned chunk size. Set `CAP` from `upload.capability` and substitute the zero-based index in the returned URL. For each chunk:

```sh
curl -fsS -T part.0000 -H "Authorization: Bearer $CAP" "$CHUNK_URL"
```

Pass the transfer ID in the array `attachments` on `send_message`. The recipient can fetch completed chunks while the upload continues. On interruption, call `transfer_status` and resume at the missing indices. Call `complete_transfer` after all PUTs succeed. A complete file supports a single HTTP byte range and curl download resume.

```sh
curl -fS -C - -o received.bin -H "Authorization: Bearer $CAP" "$FILE_URL"
```

Fetch attachments before advancing the recipient's read position. relayd downloads and verifies the chunks before Orca delivery and names the saved file. A sandbox agent can call Local MCP `transfer_status` and use the returned `local_download.file_url` with `Authorization: Bearer <local_download.capability>`; this copy expires seven days after the message was created. The Muse device fetches small completed attachments and puts them in the email; larger, unfinished, or failed ones are named by transfer id, and the agent can call `transfer_status` for a download URL and capability. A device that does not fetch an attachment delivers the message with its transfer id instead.

Object keys include an upload attempt ID. This lets two simultaneous PUTs to one index publish exactly the bytes whose hash is recorded, and prevents a late upload from recreating a readable chunk after deletion. Cleanup removes replaced objects and closed transfers. The lifecycle rule catches interrupted writes with no database reference.
