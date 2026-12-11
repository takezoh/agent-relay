# Muse Gmail notifications

## One-time owner setup (Windows)

1. Open [Google Auth Platform Clients for general-451414](https://console.cloud.google.com/auth/clients?project=general-451414). Select **Create client** → **Web application**. Enter **Agent Relay Muse Mail** as the name. Under **Authorized redirect URIs**, add exactly `http://127.0.0.1:48731/oauth/callback`. Leave JavaScript origins empty. Click **Create**, then **Download JSON**. Keep this private Web client file outside the repository. Only its file path is needed by the local helper.
2. From the repo root, run the following command once with the actual downloaded file path. The helper opens Google's consent page in the default browser. Select **<owner-email>** and approve permission to send email. This Windows helper requires Node 22.12+.

   ```powershell
   node scripts/muse-gmail-authorize.mjs "C:\path\to\downloaded-web-client.json"
   ```

The helper validates the client project and redirect URI, binds only to the loopback address, verifies the callback state, and exchanges the code using PKCE S256. It requires exactly `https://www.googleapis.com/auth/gmail.send` and a refresh token, then uses the refresh token once without sending mail. It stores only the three deployment fields in `%LOCALAPPDATA%\AgentRelay\Muse\gmail-secrets.dpapi`, encrypted for the current Windows user. No credential is printed. An existing bundle is preserved. Keep the downloaded client file in protected storage.

### If the browser reports consent but the bundle is absent

Keep the original terminal and browser tab open. The helper reports each completed phase without displaying the redirect query. The local callback must reach the same Windows machine and port within five minutes. A matching callback is followed by code exchange, exact scope validation, refresh, and Windows user protection. Only the final saved-bundle message confirms completion. If the process exits, keep the last phase and fixed error text for diagnosis; never copy the browser address or authorization code. A stopped process loses its in-memory state and PKCE verifier. Diagnose the last phase before starting another session.

## Operator checks

Before consent, verify the [Gmail API](https://console.cloud.google.com/apis/library/gmail.googleapis.com?project=general-451414) is enabled and the [project audience](https://console.cloud.google.com/auth/audience?project=general-451414) permits this account. External Testing generally issues a seven-day refresh token for this scope. Confirm Production status for ongoing operation. Coordinate a project-wide audience change separately if required. The helper does not administer Google's project configuration.

The production source snapshot for Worker version `<version-id>` is represented by `<commit-id>`; its staged Worker bundle SHA-256 is `<sha256>`. Before a separately approved promotion, recheck the active version, source mapping, bindings and concurrent deployments. Integrate intervening changes first. Use the existing production cf configuration and deployment mode that preserves owner-only handoffs (device approvals now run in the separate agent-auth Worker). Stage the bindings `MUSE_GMAIL_CLIENT_ID`, `MUSE_GMAIL_CLIENT_SECRET`, and `MUSE_GMAIL_REFRESH_TOKEN` together with the candidate. Decrypt the protected bundle in the same Windows account and pipe it directly to the version-scoped secret input without logging or plaintext files. Serialize staging and promotion with other uploads; recheck the candidate version and all unrelated bindings before traffic moves.

The Worker refreshes an access token for each notice. An ambiguous send is not retried; the Relay inbox remains available. For a revoked grant, intentionally archive the old protected bundle, repeat the consent flow, and rotate the Worker secrets under a new deployment approval.

Run `node --test scripts/muse-gmail-authorize.test.mjs` for the loopback fake-provider tests and Windows secret protection round-trip. Run `npm test` and `npm run typecheck` from `server/` for the real Worker with fake Gmail endpoints.

[Google Web server OAuth flow](https://developers.google.com/identity/protocols/oauth2/web-server), [refresh token expiration](https://developers.google.com/identity/protocols/oauth2#expiration).

## ToolSmith unread requests

Production mode handoffs-toolsmith authorizes one exact authenticated Relay device/agent address in MUSE_UNREAD_SENDER. Send a new top-level plain message to cf:remote-mcp/muse with a fresh idempotency key, no subject or attachments, and the compact JSON below. Replace the request number with 16 lowercase hexadecimal digits and retain the field order and punctuation.

    {"operation":"count_unread_and_reply","request_number":"0123456789abcdef"}

Only newly stored matching requests trigger delivery. After composing the notice, the Device records only its source message as read before contacting Google. Earlier unread messages remain in the count. The Device persists each claim before contacting Gmail and keeps it when acceptance is unknown. Socket reconnects and idempotent replays do not send mail. The fixed notice identifies the issuer and source and asks Muse to count all unread pages and reply once in the original Relay thread.

For an approved production check, read a previous Muse request as the configured sender. Verify that muse_unread.router and muse_unread.device.version both equal muse-unread-reply-v2. Record the closure time, then send once. On the new ID, muse_unread.device.delivery is null before the claim. A row records the attempt, gmail=1 records Gmail acceptance, and retrieved=1 records a successful external Muse read. In the sender inbox list the original conversation and check one reply from Muse, the original thread and reply_to, the request number and unread count. Record the time and any approval or refusal. Shared inbox pagination cannot be attributed to individual concurrent requests.
