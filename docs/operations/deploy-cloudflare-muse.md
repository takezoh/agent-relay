# Deploy Agent Relay to Cloudflare

**Status on 2026-12-06.** Steps 1–4 were completed. Worker `agent-relay` runs Version ID `<version-id>` with `DEVICE_AUTH = "access-jwt"`. `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP`, and `ACCESS_TEAM_DOMAIN` are configured as secrets. `https://<relay-host>/healthz` returns 200. Access protects `/mcp` and `/ws/device` and requires a JWT. An operator still needs to issue the Service Token.

**Validate the audience for each route.** `/ws/device` uses the device application's AUD and `/mcp` uses the MCP application's AUD. Accepting one audience on both routes would let credentials for one route authorize access to the other.

**MCP admins (`RELAY_MCP_ADMINS`).** A remote MCP client has a different device identity from the daemon. To send to the daemon's Bots, the client needs admin access. See §4.4 for the permissions and §4.4.1 for listing registered devices in Muse without granting full admin access.

## 0. Prerequisites

| Item | Example | Notes |
|---|---|---|
| Cloudflare account | **Default account**, selected on 2026-12-06 | Choose a free or paid Workers plan that supports the required SQLite and Hibernation use. |
| Hostname | Use **`<relay-host>`** for new connections. | Keep `workers_dev = false` because workers.dev bypasses Access. |
| Access self-hosted apps | Separate device and MCP apps (§4) | Devices use a **Service Token**. Muse and other MCP clients use **OAuth**. |
| Service Token | One per device | Store `CF-Access-Client-Id` and `CF-Access-Client-Secret` in the OS credential store. |
| `ACCESS_AUD_DEVICE` / `ACCESS_AUD_MCP` | AUD tags of the Access apps | The Worker requires both and checks each JWT audience against its route. |
| `RELAY_MCP_ADMINS` | MCP client principal | Grants cross-device access on `/mcp`. Empty grants no admin access. |
| `RELAY_MCP_LIST_DEVICES_CLIENT_ID` | Comma-separated verified Access identifiers | Grants cross-device visibility only to `list_devices`. Empty or unset grants no extra access. |

## 1. Authenticate once on the deployment machine

```sh
cd server
npx wrangler login          # Sign in to Cloudflare in the browser
npx wrangler whoami         # Record the account ID
```

Use `CLOUDFLARE_API_TOKEN` only if a browser is unavailable, such as in CI. Grant permissions equivalent to Workers Scripts:Edit, Zone:Read, and Access:Edit. Keep the token out of chat and files.

## 2. Deploy with the Durable Object migration (completed)

```sh
cd server
npx wrangler deploy
```

- The migration with `[[migrations]] tag = "v1" / new_sqlite_classes = ["MessageRouter"]` created the `agent-relay_MessageRouter` DO namespace with `use_sqlite: true`.
- `workers_dev = false` disables the public workers.dev URL. Add a custom domain through `routes`.

## 3. Route and DNS (configured)

The existing Worker now has `<relay-host>` as a custom domain. Use it for new connections. Keep `<relay-host>` until existing clients have migrated.

```toml
routes = [
  { pattern = "<relay-host>", custom_domain = true },
  { pattern = "<relay-host>", custom_domain = true },
]
```

## 4. Separate Access apps (created, Service Token pending)

Two `self_hosted` apps protect `/ws/device` with a Service Token and `/mcp` with user sign-in. AUD tags are public and appear as `kid` in the Access login URL. These records are for the old host. Run §7 before using the new host.

| Purpose | App name | Domain | App ID | AUD | Policy |
|---|---|---|---|---|---|
| Device (daemon) | `agent-relay device` | `<relay-host>/ws/device` | `<app-id>` | `<audience>` | `Device service tokens` (`non_identity`, include `any_valid_service_token`) |
| MCP (such as Muse) | `agent-relay mcp` | `<relay-host>/mcp` | `<app-id>` | `<audience>` | `Owner only` (`allow`, include `email: <owner-email>`) |

Team domain `<team>.cloudflareaccess.com`.

## 4.1 Set secrets (completed)

`wrangler secret put` installed `ACCESS_AUD_DEVICE` for the device app, `ACCESS_AUD_MCP` for the MCP app, and `ACCESS_TEAM_DOMAIN` without printing the values. The old `ACCESS_AUD` was removed.

```sh
cd server
jq -r .aud path/to/device-app.json | npx wrangler secret put ACCESS_AUD_DEVICE
jq -r .aud path/to/mcp-app.json    | npx wrangler secret put ACCESS_AUD_MCP
printf '%s' '<team>.cloudflareaccess.com' | npx wrangler secret put ACCESS_TEAM_DOMAIN
npx wrangler secret list   # Confirm these three secrets are set and ACCESS_AUD is absent
```

## 4.2 Validate the audience per route (implemented)

- `accessConfigFromEnv` in `server/src/core/auth.ts` reads `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, and `ACCESS_AUD_MCP`. If any is missing, it creates no verifier and both routes return 401. Partial configuration fails closed.
- `server/src/index.ts` uses `ACCESS_AUD_DEVICE` for `/ws/device` and `ACCESS_AUD_MCP` for `/mcp`. `/healthz` requires no Access authentication.
- JWT verification in `src/access-jwt.ts` continues to check JWKS, issuer, audience, expiry, and key ID rotation.
- “checks each path against its own application AUD” in `test/auth-jwt.spec.ts` verifies that device AUD on `/ws/device` returns 426 (authentication succeeded, Upgrade missing), MCP AUD there returns 403, MCP AUD on `/mcp` returns 200, device AUD there returns 403, and missing configuration returns 401 on both routes.

## 4.3 Switch DEVICE_AUTH and redeploy (completed)

Set `DEVICE_AUTH` to `"access-jwt"` in `server/wrangler.toml`, then run `npx wrangler deploy`. The separate-audience build was Version ID `<version-id>`.

## 4.4 MCP admins (`RELAY_MCP_ADMINS`)

A remote MCP client such as Muse uses a separate Service Token and device identity from the daemon. Phase 1 scoped callers to their own device, so reaching the daemon's Bot requires designating the remote principal as an admin. Admin access applies only to `/mcp`.

- For a Muse user, set the verified `email:<email>,sub:<user-id>` in the `RELAY_MCP_ADMINS` secret. The Worker verifies the JWT for the MCP app's AUD, then uses case-insensitive ASCII comparison for `email` and exact comparison for `sub`. `access:<clientId>` and bare `<clientId>` also work. Empty or unset grants no admin access.
- On `/mcp`, admins can use `list_devices` and `list_bots` across devices (`list_bots` accepts a `device_id` filter). Use `device_id` in `send_message` to target any device. Omit it only when exactly one device is registered. Multiple devices return 400 `ambiguous_device`. Zero returns 400 `no_device`. `list_messages`, `get_message`, `get_message_status`, and `acknowledge` can read or act on messages across devices so the client can retrieve replies.
- Non-admin principals see only their own device. Their `send_message` ignores `device_id`.
- `/ws/device` ignores `RELAY_MCP_ADMINS` so daemon credentials cannot broaden permissions.

Live checks on 2026-12-06 with admins enabled (Version ID `0ca688f4-9bc9-4050-82e5-326959848c7f`).

| Check | Result |
|---|---|
| `initialize` and `tools/list` on `/mcp` with a test Service Token | 200, `protocolVersion 2025-06-18`, seven tools |
| `list_bots` with another device's `device_id` | 200, empty. Non-admin callers get 403 `device_not_visible`. |
| `send_message` without `device_id` | 400 `no_device` because no devices were registered. |
| `list_devices` | Empty. No daemon device row meant `hello` had not completed and `relayd run` had not connected. |

Without a connected daemon, the check stopped before finding Developer in `list_bots`, sending, or reading a reply. Removing admins restored 403 for the same call (Version ID `<version-id>`, `RELAY_MCP_ADMINS = ""`).

**08:05–08:10.** Retried after the owner reported starting `relayd run` (admin Version ID `ccc63d81-c085-48d2-9efd-259a2b2ed20f`). `list_devices` remained empty. The VM had no relayd process or outbound 443 connection. An Upgrade request to `/ws/device` with a valid Service Token returned **426 `upgrade_required`**. Access and Worker authentication passed, but the proxy stripped the Upgrade header. The listener was reachable and the daemon's token, `--url`, and handshake still needed checking. Final Version ID `7f29ed3b-5e60-4e19-9594-74fcbb435eee`, with `RELAY_MCP_ADMINS = ""` and test token deleted.

**10:03.** On the Windows host, ran `relayd doctor` then `run` (admin Version ID `20b230e1-8749-45b8-a54c-90c47b0b30c3`). The device appeared as `access:353db92d…access`, name `DESKTOP-PJNFA6R`, platform `windows/amd64`, and `connected: true`. `list_bots(refresh: true)` failed with `bot_list_failed: exec: "orca": executable file not found in %PATH%`. The Bot list stayed empty with `observed_at: null` and stale reasons `never_observed` and `refresh_failed`. The daemon needed `relayd run --orca <orca-path>` or a PATH entry for the CLI. `send_message` returned `unknown_bot` because there was no snapshot to resolve. A valid Service Token Upgrade on `/ws/device` returned 426 `upgrade_required` after authentication. Final Version ID `6bee720d-488a-482f-b72c-e1999c4ba5be`, with `RELAY_MCP_ADMINS = ""` and test token deleted.

**10:27–10:33.** Retried with all `doctor` checks OK, Orca CLI 1.4.286, and six Bots on the Windows host (admin Version ID `e2ba1cd2-5a4d-4870-9186-6a2e7b92780c`). Polling `list_devices` every 10 seconds for about five minutes showed `DESKTOP-PJNFA6R` at `connected: false`, `last_seen` 10:26:43, `observed_at` 10:26:22, and `stale_reasons: ["offline"]`. The saved snapshot held six Bots, including Developer `c915bfa1-…`. A valid Service Token Upgrade returned 426 `upgrade_required`, confirming authentication passed. The listener and snapshot were intact, but `relayd run` was not maintaining WSS and was sending or waiting to reconnect. Final Version ID `5d3f2820-6dfa-4cd2-85c1-5f841dca4a7a`, with `RELAY_MCP_ADMINS = ""` and test token deleted.

**10:42.** With the daemon running and connected (admin Version ID `a3285630-6b62-48a1-8be2-640cd526db2e`), the relay reached the daemon. `list_devices` showed `DESKTOP-PJNFA6R` with `connected: true`, `stale: false`, and `observed_at` 10:40:32. `list_bots` returned six Bots, including Developer `c915bfa1-…`. `send_message` accepted `msg_b15a7bde267c` at 10:42:16, with `daemon_at` 10:42:16.354. Later status showed `state: queued`, `attempts: 2`, and `has_reply: false`. `last_error` was `orca send refused: code=no_active_sender_terminal: Could not determine the calling terminal for this orchestration command. Pass --from with your own terminal's handle …`. Delivery stopped between daemon and Orca because the daemon was outside a live Orca terminal and lacked `AGENT_RELAY_ORCA_FROM` or `--orca-from`. `list_messages` stayed empty. Mailbox polling also required the terminal identity in that configuration. Set `--orca-from` or run inside a live terminal. Relay, Access, AUD, and snapshot checks passed. Final Version ID `da4e2afb-6e42-46f3-9b35-cab75bea9592`, with `RELAY_MCP_ADMINS = ""` and test token deleted.

**10:53.** Set `AGENT_RELAY_ORCA_FROM=term_4f0c2c39-…` (admin Version ID `1ffa3d3c-a1c7-490a-bd64-a36e36608cd5`). `list_devices` showed `connected: true` and `stale: false`. `list_bots` returned six Bots. `send_message` accepted `msg_01d44e1b9ab6` at 10:53:21 with `daemon_at` 10:55:32, but delivery stopped with `orca send refused: code=runtime_error: There is no bot named c915bfa1-… on this computer. Developer is on orca.sbx: use --on orca.sbx --to bot:Developer.` After more than three minutes of polling, status was `state: queued`, `attempts: 2`, and `has_reply: false`, with an empty inbox. The adapter supplied only `--to bot:<uuid>` and missed `--on <host>` for the target on `orca.sbx`. The previous `no_active_sender_terminal` error was resolved. Final Version ID `fd252121-441f-4364-9e76-a8d9bb983a2c`, with `RELAY_MCP_ADMINS = ""` and test token deleted.

**11:00.** Retried after implementing `--on` (admin Version ID `d73d3fab-ac90-4bfd-b87f-919de931a00f`). Relay-to-daemon delivery worked for `msg_326a38a4a30d` with `daemon_at` 11:00:31. The running daemon predated the change and still returned `There is no bot named … on this computer … use --on orca.sbx`. Commit `9280515` added `--orca-on` and one retry that learns the host from the error. Rebuilding and restarting `relayd.exe` on Windows would pass `--on orca.sbx`. Final Version ID `fbe15571-944c-49e0-8ad9-c4c2669d1df9`, with `RELAY_MCP_ADMINS = ""` and test token deleted.

**11:15–11:20.** Completed the round trip from this VM without using the owner's machine (admin Version ID `2674ee73-40bf-49d9-a0a6-dee9a92b5303`). `list_devices` on `/mcp` showed `orca` on linux/amd64 with `connected: true`. `send_message` to Developer accepted `msg_64c430b98d10`, the daemon delivered it as Orca `msg_a01f3e682b05`, and `reply_received` appeared at 11:19:58. Inbox entry `msg_ffa85b9d3a31` had `reply_to: msg_64c430b98d10`. The recorded Bot reply began “relay-self-20261206-1: Developer 受信・1 行返信 OK…” (Developer received the message and returned one line). The path used live Cloudflare and Orca through to reply retrieval.

The VM shell passed the Orca agent session environment, including `ORCA_AGENT_SESSION_ID` and `ORCA_TERMINAL_HANDLE`, to `relayd run`. Orca treated `--orca-from term_…` as a different caller and returned `consumer_fenced` with a request to remove `--from`. Start the daemon with those variables removed (`env -u ORCA_AGENT_SESSION_ID -u ORCA_TERMINAL_HANDLE …`) or omit `--from` and run as the current session. This behavior comes from Orca's live identity rules and does not reproduce in local `go test`. Final Version ID `835969d9-a0a2-4bad-8682-9ee1963e2ef3` had `RELAY_MCP_ADMINS = ""`. Both test Service Tokens were deleted and the daemon stopped.

### 4.4.1 List all registered devices in Muse

`RELAY_MCP_LIST_DEVICES_CLIENT_ID` grants the selected principal visibility of all registered devices, including offline devices, in `list_devices`. Existing permissions still apply to `list_bots`, delivery, reading messages, and marking them read.

1. Connect from Muse to the existing `/mcp` with the target account. In the Cloudflare Zero Trust Access authentication logs, find the allow event that matches the connection time and MCP app. Check the authentication method and email address. This uses the event log without retrieving or sharing a JWT, Cookie, or Service Token secret.
2. Verify the Access user ID in the same authentication event.
3. Set `RELAY_MCP_LIST_DEVICES_CLIENT_ID` to `email:<email>,sub:<user-id>`. The Worker uses case-insensitive ASCII comparison for `email` and exact comparison for `sub` in the verified MCP JWT. Bare values still compare exactly with `clientId`. Configure real identifiers in the Cloudflare binding and keep them out of the repository. Empty or unset grants no extra permission.
4. After applying the setting, confirm that Muse's `list_devices` shows known registered devices. In the same account, call `list_bots` with another device ID and expect `device_not_visible`.

## 5. Start the daemon on Windows

Run `relayd.exe run` in PowerShell.

```powershell
relayd.exe run `
  --url wss://<relay-host>/ws/device `
  --orca "C:\path\to\orca.exe" `
  --token-file "$env:APPDATA\agent-relay\token.json"
```

Pass the Orca CLI executable to `--orca`. Save `client_id` and `client_secret` in the token file with a user-only ACL. For a logon task example, see the [daemon README](../../daemon/README.md#windows-task-scheduler).

## 6. Connect Muse

1. Register `https://<relay-host>/mcp` as a Muse Custom Connector and authorize it with OAuth.
2. Try `initialize`, `tools/list`, `list_bots`, `send_message`, and `list_messages` in that order.
3. Muse support for OAuth 2.1 dynamic client registration is unverified. Choose the Access OAuth client type after confirming what Muse supports.

## 7. Verify connectivity in order

Before configuring new connections, verify that `/healthz` on `<relay-host>` returns 200 and that Cloudflare Access protects unauthenticated `/mcp` and `/ws/device` requests.

These measurements were taken on the old host on 2026-12-06 after enabling Access and again after deploying the separate AUDs.

| Check | Command | Observed result |
|---|---|---|
| Worker is up | `curl -s https://<relay-host>/healthz` | 200 `{"ok":true,...,"deviceAuth":"access-jwt"}` |
| MCP Access | `curl -i -X POST https://<relay-host>/mcp` without JWT | 302 to the MCP login page at `https://<team>.cloudflareaccess.com/cdn-cgi/access/login/<relay-host>?...&kid=1eb04c35…` |
| MCP Access | `curl -i https://<relay-host>/mcp` | Same 302, including when opened in a browser |
| Device authentication | `curl -i https://<relay-host>/ws/device` without Service Token, with or without Upgrade | 403 Access error page, with no sign-in link |
| Invalid MCP JWT | `curl -i -X POST …/mcp -H 'Cf-Access-Jwt-Assertion: <invalid>'` | 302 to sign-in |
| Invalid device JWT | `curl -i …/ws/device -H 'Cf-Access-Jwt-Assertion: <invalid>'` | 403 |
| Invalid Service Token | `curl -i -X POST …/mcp -H 'CF-Access-Client-Id: x' -H 'CF-Access-Client-Secret: y'` | 401 |

On the deployed host, Access rejects a JWT with the other application's AUD before the Worker sees it. The workerd tests in §4.2 verify the Worker's 403 for that case.

An operator can perform the remaining live checks.

| Step | Command | Expected |
|---|---|---|
| Device authentication | `relayd doctor` | `device auth ok` after issuing the Service Token |
| WebSocket | `relayd run` logs | Connection and heartbeat |
| Delivery | `send_message` from MCP | `accepted`, followed by daemon delivery to live Orca |
| Reply | `list_messages` | `reply_received` and `has_reply: true` |

Access validates first in the deployed environment. Checking a valid JWT requires a device Service Token or browser sign-in for `/mcp`. The workerd tests in §4.2 verify route-specific audiences.

## 8. Roll back

- Run `npx wrangler rollback` to restore the previous Worker version. DO data persists. To delete it, export it before running `wrangler delete`.
- Stop the daemon before removing Access apps or Service Tokens, since the device will lose connectivity.
- Keep `workers_dev` set to `false`.

## 9. Deploy from this VM with an API token

Wrangler in this sandbox is logged out. Choose one of the following options. Keep the token out of chat.

1. **Deploy on the host (recommended).** Run `npx wrangler login` on the host, then follow step 2 onward. The VPS and browser work stay on the host.
2. **Deploy from this VM.** Create a Cloudflare API token with the scopes below and save it with mode 0600 at `/home/agent/.cf-agent-relay.token`. Read it as shown below. Revoke it and delete the file when done.

   ```sh
   cd server && CLOUDFLARE_API_TOKEN="$(cat /home/agent/.cf-agent-relay.token)" npx wrangler whoami
   ```

Minimum scopes

- Account: **Workers Scripts:Edit**
- Zone `<zone>`: **Zone:Read**, **DNS:Edit**, and **Access: Apps and Policies:Edit**

`workers_dev=false` avoids the need for permissions to create a public route.
