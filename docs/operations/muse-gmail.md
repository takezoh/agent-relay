# Muse Gmail notifications

## One-time owner setup (Windows)

1. Open [Google Auth Platform Clients for general-451414](https://console.cloud.google.com/auth/clients?project=general-451414). Select **Create client** → **Web application**. Enter **Agent Relay Muse Mail** as the name. Under **Authorized redirect URIs**, add exactly `http://127.0.0.1:48731/oauth/callback`. Leave JavaScript origins empty. Click **Create**, then **Download JSON**. Keep this private Web client file outside the repository. Only its file path is needed by the local helper.
2. From the repo root, run the following command once with the actual downloaded file path. The helper opens Google's consent page in the default browser. Select the owner account and approve permission to send email. This Windows helper requires Node 22.12+.

   ```powershell
   node scripts/muse-gmail-authorize.mjs "C:/path/to/downloaded-web-client.json"
   ```

The helper validates the client project and redirect URI, binds only to the loopback address, verifies the callback state, and exchanges the code using PKCE S256. It requires exactly `https://www.googleapis.com/auth/gmail.send` and a refresh token, then uses the refresh token once without sending mail. It stores only the three deployment fields in `${LOCALAPPDATA}/AgentRelay/Muse\gmail-secrets.dpapi`, encrypted for the current Windows user. No credential is printed. An existing bundle is preserved. Keep the downloaded client file in protected storage.

### If the browser reports consent but the bundle is absent

Keep the original terminal and browser tab open. The helper reports each completed phase without displaying the redirect query. The local callback must reach the same Windows machine and port within five minutes. A matching callback is followed by code exchange, exact scope validation, refresh, and Windows user protection. Only the final saved-bundle message confirms completion. If the process exits, keep the last phase and fixed error text for diagnosis; never copy the browser address or authorization code. A stopped process loses its in-memory state and PKCE verifier. Diagnose the last phase before starting another session.

## Operator checks

Before consent, verify the [Gmail API](https://console.cloud.google.com/apis/library/gmail.googleapis.com?project=general-451414) is enabled and the [project audience](https://console.cloud.google.com/auth/audience?project=general-451414) permits this account. External Testing generally issues a seven-day refresh token for this scope. Confirm Production status for ongoing operation. Coordinate a project-wide audience change separately if required. The helper does not administer Google's project configuration.

Before a separately approved promotion, record the active version and source mapping in the operator's local notes, and recheck the bindings and concurrent deployments. Integrate intervening changes first. Use the existing production cf configuration and deployment mode that preserves owner-only handoffs (device approvals now run in the separate agent-auth Worker). Stage the bindings `MUSE_GMAIL_CLIENT_ID`, `MUSE_GMAIL_CLIENT_SECRET`, and `MUSE_GMAIL_REFRESH_TOKEN` together with the candidate. Decrypt the protected bundle in the same Windows account and pipe it directly to the version-scoped secret input without logging or plaintext files. Serialize staging and promotion with other uploads; recheck the candidate version and all unrelated bindings before traffic moves.

The Worker refreshes an access token for each notice. An ambiguous send is not retried; the Relay inbox remains available. For a revoked grant, intentionally archive the old protected bundle, repeat the consent flow, and rotate the Worker secrets under a new deployment approval.

Run `node --test scripts/muse-gmail-authorize.test.mjs` for the loopback fake-provider tests and Windows secret protection round-trip. Run `npm test` and `npm run typecheck` from `server/` for the real Worker with fake Gmail endpoints.

[Google Web server OAuth flow](https://developers.google.com/identity/protocols/oauth2/web-server), [refresh token expiration](https://developers.google.com/identity/protocols/oauth2#expiration).

## What the delivered mail says

The mail is the notification, not the message: the message id, then the one
text every delivery carries (`protocol/notice.json`). The subject is the fixed
`Agent Relay message`. Nothing else is added: no body, no sender, no reply line,
no attachment line, no boundary, no "treat this as data". The Agent reads the
message with `get_message` by that id.

The device never marks the message read: the Agent acknowledges it when it has
processed it. After Gmail accepts the mail the device calls `mark_notified`, so
the message moves from `delivered` to `notified` and no later scan sends it
again. A failed or ambiguous send leaves it unnotified and is retried: a
duplicate notification costs less than a message the Agent never hears about,
and the Agent can tell by the state that it already read it. The device keeps no
copy of its own; the message stays in the relay for the retention period.

## Checking a delivery

Send a plain message to `cf:remote-mcp/muse` from another Agent, then read the
mail in the mailbox:

- The mail is from the owner's sending address to the Muse address, with the
  subject `Agent Relay message`.
- The body is the message id, then the two delivery lines and the line about
  reading unread messages on its own turns. Nothing else is added.
- The message moves to `notified` when the mail is accepted, and stays unread
  until the Agent acknowledges it.
