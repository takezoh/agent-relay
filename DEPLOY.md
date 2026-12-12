# Deploy

The relay is deployed with the `cf` tool from `server/`. Hostnames, origins,
audiences, service-token client ids, account ids and version ids stay in the
operator's local configuration and are not stored in this repository.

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

The ToolSmith Handoff and approval identities are read from
`${LOCALAPPDATA}/AgentRelay/ToolSmith\`.

## Deploy

```sh
cd server
npm ci
npm test
npm run typecheck
npx cf deploy --mode handoffs-toolsmith
```

The deploy applies Durable Object migrations, retires the old approval class
with the `deleted` tombstone, and sets the triggers from the local configuration.
The Human/device Access applications and their paths are managed separately; keep
one audience per route, and enable client OAuth on each `/<device>/mcp`
application.

## Verify

Use the operator's host in place of `<relay-host>`:

| Check | Expected |
|---|---|
| `GET https://<relay-host>/healthz` | 200 |
| `GET https://<relay-host>/device/ws` without a Service Token | 403 |
| `POST https://<relay-host>/<device>/mcp` without a session | 401 with a `Bearer` challenge naming `resource_metadata` |
| `POST https://<relay-host>/mcp/<agent>` | not served (the generic route is retired) |

## Rollback

Record the current deployment and version id locally before deploying. Restore
the previous version through the Cloudflare dashboard or `cf`, and revert the
local configuration and Access paths together. The retired Durable Object class
is forward-only: a version that declares it again starts with an empty namespace.

The full runbook, including Agent Auth, Access, the Dots egress service and
rollback, is
[`docs/operations/deploy-cloudflare.md`](docs/operations/deploy-cloudflare.md).
