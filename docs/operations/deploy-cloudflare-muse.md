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
  "museUnreadSender": "<sender-device-address>",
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
  - Muse, Duet and Dots: `/<device>/mcp` on the relay host, owner login;
  - human: `/handoff/read/*` on the relay host and `/approval/*` on the
    approval host, owner login.
- Worker secrets: `ACCESS_TEAM_DOMAIN`, `ACCESS_AUD_DEVICE`, `ACCESS_AUD_MCP`,
  `ACCESS_AUD_MUSE`, `ACCESS_AUD_DUET`, `ACCESS_AUD_DOTS`, `ACCESS_AUD_HUMAN`.
  `ACCESS_AUD_MCP` is an optional legacy exclusion audience.
- ToolSmith Service Tokens for the Handoff connector and, when used, the
  approval machine caller.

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
- The approval machine API is `/device/approvals/*` and `/mcp` on the approval
  host; the human decision page is `/approval/*`.

## Verification

Use the operator's hosts; the repository only contains placeholders.

| Check | Expected |
|---|---|
| `GET https://<relay-host>/healthz` | 200 |
| `GET https://<relay-host>/device/ws` without a Service Token | 403 |
| `POST https://<relay-host>/muse/mcp` without a session | 401 or a login redirect |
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
