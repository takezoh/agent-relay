# Deploy Agent Relay and Agent Auth to Cloudflare

This is the deployment guide. Hostnames, audiences, service-token client ids,
app ids, account ids and version ids are **not** stored in this repository. The
operator keeps them in a local deploy configuration next to the ToolSmith
configuration.

## Operator configuration

`server/cloudflare.config.ts` reads
`${LOCALAPPDATA}/AgentRelay/deploy\relay.json`:

```json
{
  "domains": ["<relay-host>", "<legacy-relay-host>"],
  "publicOrigin": "https://<relay-host>",
  "handoffOrigin": "https://<relay-host>",
  "museNoticeFrom": "<owner-email>",
  "museNoticeTo": "<muse-address>"
}
```

The ToolSmith identities are read from
`${LOCALAPPDATA}/AgentRelay/ToolSmith\handoff-transport.json` and
`approval-deploy.json`. Never commit either directory.

The `agent-auth` repository reads
`${LOCALAPPDATA}/AgentRelay/deploy\agent-auth.json`:

```json
{ "domain": "<approval-host>", "origin": "https://<approval-host>" }
```

## Prerequisites

- A Cloudflare account and the zone that serves `<relay-host>`.
- Workers with Durable Objects (SQLite) and R2 enabled.
- Access applications:
  - device: `<relay-host>/device/*`, policy `non_identity` with
    `any_valid_service_token`;
  - Muse, Duet and Dots: `/<device>/mcp` on the relay host, owner login, and
    client OAuth enabled on each of those applications (see below);
  - human: `/handoff/read/*` on the relay host and `/approval/*` on the
    approval host, owner login.
- Worker secrets: `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP`,
  `ACCESS_AUD_MUSE`, `ACCESS_AUD_DUET`, `ACCESS_AUD_DOTS`, `ACCESS_AUD_HUMAN`.
  `ACCESS_AUD_MCP` is an optional legacy exclusion audience. Dots also reads
  `DOTS_ACCESS_SUBJECTS`: the verified subjects allowed on `/dots/mcp`, which
  must include the `sub` the OAuth token carries. Duet reads `DUET_FIRE_URL`
  and `DUET_FIRE_TOKEN`; see [Duet notifications](duet-fire.md).
- ToolSmith Service Tokens for the Handoff connector and, when used, the
  approval machine caller.
- For Dots, configure the Worker and the egress service as described in
  [Deploy the Dots egress service](#deploy-the-dots-egress-service).

## MCP client OAuth for a device route

The Worker serves no OAuth: it has no authorization server and no standard
`/.well-known/oauth-protected-resource` (that path answers the Worker's own
`404 not_found`). Cloudflare Access is the authorization server for MCP
clients, so each `/<device>/mcp` application carries the OAuth configuration:

- `oauth_configuration.enabled: true`;
- `oauth_configuration.grant`: `session_duration` and a short
  `access_token_lifetime` (the refresh token carries the session);
- `oauth_configuration.dynamic_client_registration.enabled: true` with
  `allowed_uris` holding the exact callback URI of every client that connects.
  For Claude, that is `https://claude.ai/api/mcp/auth_callback`.
  One entry per client; a client that issues a new identifier (a recreated
  ChatGPT connector, for example) needs a new entry. Leave
  `allow_any_on_localhost` and `allow_any_on_loopback` false unless a loopback
  client is intended.

Configure it per application. Enabling OAuth does not change an application's
`aud`, so the deployed `ACCESS_AUD_<DEVICE>` secret stays valid. `update`
re-sends the whole application, so read it first and keep `policies`,
`self_hosted_domains`/`destinations` and `session_duration` from the read:

```sh
cd server
node node_modules/cf/bin/cf zero-trust access applications get <app-id>
# add oauth_configuration to that JSON and drop id, uid, aud, created_at and
# updated_at
node node_modules/cf/bin/cf zero-trust access applications update <app-id> \
  --body "$(cat <app-body.json>)" --dry-run
node node_modules/cf/bin/cf zero-trust access applications update <app-id> \
  --body "$(cat <app-body.json>)"
```

Symptoms to recognise:

| Symptom | Cause |
|---|---|
| A client reports that it cannot detect OAuth settings, and `POST /<device>/mcp` answers `302` to `…/cdn-cgi/access/login/…` | OAuth is not enabled on the application; its protected-resource metadata lists only `cloudflared` |
| `{"error":"invalid_request","error_description":"Redirect URI not allowed by application configuration"}` from `…/cdn-cgi/access/oauth/authorization` | the client's callback URI is missing from `dynamic_client_registration.allowed_uris` |
| `403` after a successful login | the route's audience differs from the application's `aud`, or, on Dots, the token's `sub` is not in `DOTS_ACCESS_SUBJECTS` |

## Deploy the relay

```sh
cd server
npm ci
npm test
npm run typecheck
npx cf deploy --mode handoffs-toolsmith
```

`cf` reads `cloudflare.config.ts` and the operator configuration above. It
applies the Durable Object migrations, retires the old approval class with the
`deleted` tombstone, and sets the custom domains from the local config. Do not
commit the config file or the generated `.cloudflare/` state.

## Deploy the Dots egress service

Dots does not deliver from the Worker. `RemoteMcpDevice` signs the callback
body and POSTs it to `DOTS_EGRESS_URL`, which must be an `https:` URL without
credentials, and the egress service resolves and checks a public address for
every delivery before connecting. The Worker fails the delivery when
`DOTS_EGRESS_URL` or `DOTS_EGRESS_TOKEN` is missing.

1. Build from the repository root: `go build ./server/dots-egress`.
2. Run it behind a trusted TLS terminator and set:
   - `DOTS_EGRESS_TOKEN`: at least 32 characters, the same value as the Worker
     secret;
   - `DOTS_CALLBACK_HOSTS`: the exact comma-separated public hostnames the
     receiving service operates, the same list on both processes. The service
     refuses to start on a non-public name, and the Worker rejects a
     subscription whose callback host is absent;
   - `DOTS_EGRESS_LISTEN`: optional; the default is loopback
     `127.0.0.1:8788`.
3. Route HTTPS requests for the exact `/deliver` path to the listener.
   For a Cloudflare Tunnel, route this path to the loopback listener and use
   `http_status:404` as the final ingress rule.
4. In the Cloudflare dashboard, set the Worker secret `DOTS_EGRESS_URL`
   to `https://<egress-host>/deliver`.
   Use the final URL. The Worker rejects redirects from egress.
5. In the same settings, add `DOTS_EGRESS_TOKEN` and `DOTS_CALLBACK_HOSTS`
   as secrets with the values used by the egress service. The Worker sends
   the token as a bearer credential. Allow only the hostname from `delivery.url` for each
   callback that you have confirmed the receiving service operates.
6. Set `ACCESS_AUD_DOTS` to the Dots Access application's audience. Include
   the owner's verified OAuth `sub` in `DOTS_ACCESS_SUBJECTS` on the Worker.

### Verify a Dots subscription

Sign in to the Dots connector as the allowed owner and create an
`inbox.unread` subscription. On a new subscription, the callback must return
a 2xx status and a JSON object that echoes the signed verification request's
`challenge`. Keep the response body within 1024 bytes. Check the
`events/subscribe` result for an `id` and a `refreshBefore` time.
If you use a ChatGPT task, also confirm the task is
enabled. To check delivery, send a new relay message to Dots and confirm
that the event carries its `message_id` and the task reads the message by it.
Repeat with a reply. Keep the
callback URL, signing secret, and bearer token out of logs.

A `destination_rejected` error means the Worker rejected the callback URL.
Check its hostname against `DOTS_CALLBACK_HOSTS`. For `challenge_failed`,
check the HTTPS route, shared bearer token, egress allowlist, and challenge
response. Egress returns `401` for an invalid bearer token and `400` for a
callback host outside its allowlist.

Subscription grants last up to 24 hours. Dots retries event deliveries after
transport failures, `408`, `429`, and `5xx`, up to five total attempts.

## Deploy Agent Auth

```sh
cd agent-auth
npm ci
npm test
npm run typecheck
npx cf deploy --secrets-file <secrets.json>
```

The secrets file contains `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_MACHINE`,
`ACCESS_AUD_HUMAN`, `AGENT_APPROVAL_CALLERS` and
`AGENT_AUTH_OTHER_AUDIENCES`. The machine audience is the device Access
application; the caller registry still restricts it to registered client ids.
The human audience is the owner approvals application. Delete the secrets file
after the deploy.

## Access boundaries

- One audience per route. Never let a device token satisfy a human route or an
  MCP audience satisfy the device route.
- The generic `/mcp/<agent>` route is retired: a client reaches a device only
  through `/<device>/mcp`.
- Each `/<device>/mcp` application enables client OAuth and hands out only its
  own `aud`; a token minted for one device route must not satisfy another.
- The approval machine API is `/device/approvals/*` and `/mcp` on the approval
  host; the human decision page is `/approval/*`.

## Verification

Use the operator's hosts; the repository only contains placeholders.
`<team-domain>` is the Access team domain in `ACCESS_TEAM_DOMAIN`.

| Check | Expected |
|---|---|
| `GET https://<relay-host>/healthz` | 200 |
| `GET https://<relay-host>/device/ws` without a Service Token | 403 |
| `POST https://<relay-host>/<device>/mcp` without a session | 401 with `Www-Authenticate: Bearer realm="OAuth" … resource_metadata="https://<relay-host>/.well-known/cloudflare-access-protected-resource/<device>/mcp"` |
| `POST <dots-egress-url>/deliver` without the bearer token | 401 |
| `GET <dots-egress-url>` or any other path | 404 |
| `GET https://<relay-host>/.well-known/cloudflare-access-protected-resource/<device>/mcp` | 200; `resource` is that route and `authentication_methods` contains `oauth` |
| `GET https://<team-domain>/.well-known/oauth-authorization-server` | 200 with `authorization_endpoint`, `token_endpoint`, `registration_endpoint` and `S256` |
| `GET https://<relay-host>/.well-known/oauth-protected-resource` | 404 `not_found`; the Worker serves no standard metadata |
| `…/cdn-cgi/access/oauth/authorization` with a callback URI absent from `allowed_uris` | `invalid_request`, redirect URI not allowed |
| `GET https://<approval-host>/healthz` | 200 |
| `GET https://<approval-host>/approval/<id>` without a session | login redirect |
| `GET https://<approval-host>/device/approvals/<id>/result` without a token | 403 |
| Create an approval with the registered service token | 201 and an approval URL |
| Poll the same request with the same token | 200 `pending` |

The human decision needs an interactive Access session. `cf access token`
requires `cf access login` first; the approval subject in the request must be
the human token's `sub`, not its email.

## Rollback

Record the current deployments and version ids in the operator's local notes
before deploying. `cf workers deployments list` shows the history. Roll back
through the dashboard or `cf` to a known version, and revert the local deploy
config and Access paths together. The retired Durable Object class is
forward-only; a rollback that declares it again starts with an empty namespace.
