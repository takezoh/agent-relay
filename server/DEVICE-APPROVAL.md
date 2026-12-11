# Device approvals

A trusted device requests a human decision for one exact operation. The relay stores the operation and decision. The requesting device chooses and runs its own allowlisted tools. An approved operation is available for execution only until its expiry. The relay accepts a result from the same device until the retention deadline so a device can recover a lost upload after expiry.

## HTTP interface

Use the public HTTPS relay origin configured in `HANDOFF_ORIGIN`. Authenticate `/device/approvals/*` with the existing device Service Token Access application. Set `ACCESS_APPROVAL_CLIENT_ID` to the exact Client ID of the Service Token dedicated to ToolSmith. The Worker checks the signed Access JWT's `common_name` against this ID on creation, polling and result upload. Both approval surfaces return 404 while this setting is unset or blank. The approval endpoints ignore the WebSocket host label.

- `PUT /device/approvals/{id}` with `application/json` creates an operation. Supply `tool` (an identifier), `input` (an exact string up to 8,192 UTF-16 code units), `approver` (the designated human's Access subject), and `expiresAt` (Unix milliseconds). The maximum body is 32 KiB. The ID consists of a 13-digit Unix millisecond timestamp, a hyphen, and 32 random lowercase hex digits. Expiry must be within 15 minutes of that timestamp. Use a synchronized clock. Save the ID and operation before sending and repeat both on a retry. Creation returns 201 and the approval URL. An identical retry returns 200, while an attempt to alter a bound operation returns 409.
- Share the returned `/approval/{id}` URL with the designated person. Viewing the page, including a preview, does not decide. It shows the authenticated requesting device, tool, exact input as a quoted string with invisible formatting escaped, approver subject, expiry and current status. Approval and denial require an explicit form POST with the exact origin and the request's secret form value. The first valid POST wins. Revisit the page to see the outcome after an uncertain response.
- `GET /device/approvals/{id}/result` returns `pending`, `approved`, `denied`, `expired`, or `completed`. Only `approved` includes the immutable operation for execution. Only `completed` includes the stored result. Use a bounded polling interval.
- `PUT /device/approvals/{id}/result` with `text/plain` stores up to 32 KiB of UTF-8 result data for an approved request. An identical retry returns 200. An attempt to change the result returns 409. Other devices cannot read the request or publish its result. The relay bounds request and result replay to 24 hours from the ID timestamp. A storage alarm removes the live record. Backups and provider retention are separate.

## Local demonstration

Run `node --test scripts/device-approval.test.mjs` from the repository root. The test runs the same local tool across concurrent processes and a restart with dummy data. The browser decision and HTTP interface are exercised by `npm test` in `server`.

The demonstration client uses `RELAY_APPROVAL_ORIGIN`, `CF_ACCESS_CLIENT_ID`, `CF_ACCESS_CLIENT_SECRET` and `RELAY_APPROVAL_STATE` from the environment. Use a private persistent directory on a local filesystem with hard-link support. Restrict directory access to the device process and prune receipts older than the replay window. An interrupted run can leave a private temporary file. The filesystem and host determine durability across power loss.

1. Run `node scripts/device-approval.mjs new-id` and retain the ID. Save a JSON operation with `tool` set to `demo.record_text`, dummy text in `input`, the human's subject in `approver`, and an integer millisecond expiry no more than 15 minutes past the timestamp in the ID.
2. Run `node scripts/device-approval.mjs request ID operation.json`. Ask that human to open the returned URL and decide. Use `node scripts/device-approval.mjs status ID` to check status.
3. Run `node scripts/device-approval.mjs run ID`. The tool's effect is an immutable local receipt. Publishing it by an exclusive hard link gives concurrent processes a single committed file. The same file supplies the result after a process restart. Repeating the command reuses the receipt or returns the result already stored by the relay.

Real tools that affect outside systems need their own durable idempotency keys or reconciliation for uncertain outcomes. In particular, a crash after an outside effect and before recording its receipt can leave the outcome unknown. This demo establishes deduplication for the local file effect.

## Live enablement and rollback

### Deployment configuration

The production configuration in `cloudflare.config.ts` uses declarative SQLite exports. The `approvals` mode enables device approvals. The `handoffs-toolsmith` mode also enables Handoff and its dedicated device MCP endpoint. The deployment host supplies the approval Client ID and human audience through its local ToolSmith configuration. The Service Token secret belongs only on the client.

### When Handoff is also enabled

- Cover `/handoff/read/*` and `/approval/*` on the configured origin with one interactive Cloudflare Access application limited to the relay owner. Set its audience in `ACCESS_AUD_HUMAN` and keep it distinct from the device, generic MCP, Muse, Duet and Dots audiences. A human token must carry a verified email and subject. Device approvals still verify the stored approver subject. The owner's Handoff reads use the Access policy. Leave Handoff write routes and assets available to anonymous users.
- Migrate from `ACCESS_AUD_HANDOFF_READER` by extending the existing human Access app to the approval path and setting `ACCESS_AUD_HUMAN` to the same audience before switching code. Legacy Handoffs retain their stored reader restriction until expiry.
- Apply the approval Durable Object binding and migration in the target environment, checking real migration history for tag collisions. Preserve the Handoff class, bucket, lifecycle and cleanup bindings. Verify actual Access routing and assertions for the human and device paths, direct and alternate-host behavior, distinct device token scoping, browser decisions, retry behavior and provider log redaction with dummy data. Plan edge rate limits for device creation and polling. The approval data can contain exact tool inputs and results, so restrict access to storage and logs.
- Record a known-good, migration-compatible Worker/config pair before enablement. To suspend approvals while preserving Handoff, use a forward Worker change that disables the approval routes and retains the approval class and binding for alarms. For a full rollback, restore the prior Handoff reader Access path, audience configuration and compatible Worker together. Keep cleanup running on both classes and the private bucket. Configuration rollback cannot undo actions already taken by a device.
