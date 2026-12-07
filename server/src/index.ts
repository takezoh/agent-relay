/**
 * Worker entry.
 *
 * Order is deliberate: route (pure) -> authenticate the caller -> hand the
 * request to the single MessageRouter Durable Object, which owns all state.
 *
 * The Worker never reads a device identity from the caller: it derives it from
 * the verified credential and passes it to the DO in `x-relay-device`
 * (design F10 — a sender handle is a self-declaration, not authentication).
 */

import type { AccessConfig, AccessAudienceKind, AccessJwtVerifier } from "./core/auth.js";
import {
  accessConfigFromEnv,
  authenticateDevice,
  authInputFromEnv,
  normaliseMode,
} from "./core/auth.js";
import { isMcpAdmin, parseMcpAdmins } from "./core/authorization.js";
import { healthBody, matchRoute } from "./core/routing.js";
import { createAccessJwtVerifier } from "./access-jwt.js";
import { ROUTER_NAME } from "./durable-object.js";

export { MessageRouter } from "./durable-object.js";

// Not exported: the Workers runtime treats every named export of the entry
// module as a handler (`function or ExportedHandler`) and refuses to start when
// it finds a plain value. `wrangler dev` failed on MAX_MCP_BODY_BYTES until
// these two became local constants; vitest never noticed because it imports the
// default handler only.
const VERSION = "0.2.0";
const MAX_MCP_BODY_BYTES = 1024 * 1024;

const verifiers = new Map<string, AccessJwtVerifier>();

/**
 * Access verification is per route: `/ws/device` sits behind the Service Token
 * application and `/mcp` behind the owner-login one, so each trusts its own
 * AUD. Sharing one AUD would let a service token holder (or the reverse) cross
 * the boundary. `accessConfigFromEnv` returns nothing until both are set.
 */
function accessVerifierFor(config: AccessConfig, kind: AccessAudienceKind): AccessJwtVerifier {
  const audience = kind === "device" ? config.device : config.mcp;
  const cacheKey = `${config.teamDomain}\u0000${audience}`;
  let verifier = verifiers.get(cacheKey);
  if (!verifier) {
    verifier = createAccessJwtVerifier({ teamDomain: config.teamDomain, audience });
    verifiers.set(cacheKey, verifier);
  }
  return verifier;
}

export default {
  async fetch(request: Request, env: RelayEnv, _ctx: ExecutionContext): Promise<Response> {
    const url = new URL(request.url);
    const route = matchRoute({ method: request.method, path: url.pathname });

    if (route.kind === "error") {
      return json(
        { ok: false, error: { code: route.code, message: route.message } },
        route.status,
      );
    }

    if (route.kind === "health") {
      return json(
        healthBody({
          version: VERSION,
          now: new Date().toISOString(),
          deviceAuthMode: normaliseMode(env.DEVICE_AUTH),
        }),
        200,
      );
    }

    const accessConfig = accessConfigFromEnv(env);
    const verifyAccessJwt = accessConfig
      ? accessVerifierFor(accessConfig, route.kind === "device-ws" ? "device" : "mcp")
      : undefined;
    const decision = await authenticateDevice({
      headers: request.headers,
      ...authInputFromEnv(env),
      ...(verifyAccessJwt ? { verifyAccessJwt } : {}),
    });
    if (!decision.ok) {
      return json(
        { ok: false, error: { code: decision.code, message: decision.message } },
        decision.status,
        { "www-authenticate": `Bearer realm="agent-relay", error="${decision.code}"` },
      );
    }

    const namespace = env.RELAY_ROUTER;
    if (!namespace || typeof namespace.idFromName !== "function") {
      return json(
        {
          ok: false,
          error: {
            code: "router_unbound",
            message: "RELAY_ROUTER is not bound. The deployment is incomplete; no request was served.",
          },
        },
        501,
      );
    }
    const stub = namespace.get(namespace.idFromName(ROUTER_NAME));

    const headers = new Headers();
    headers.set("x-relay-device", decision.identity.deviceId);
    headers.set("x-relay-client", decision.identity.clientId);
    headers.set("x-relay-via", decision.identity.via);

    // RELAY_MCP_ADMINS is an /mcp-only policy: it never applies to a daemon's
    // `/ws/device` connection, so a device cannot widen its own reach.
    if (
      route.kind === "mcp" &&
      isMcpAdmin(decision.identity, parseMcpAdmins(env.RELAY_MCP_ADMINS))
    ) {
      headers.set("x-relay-admin", "1");
    }

    if (route.kind === "device-ws") {
      if ((request.headers.get("upgrade") ?? "").toLowerCase() !== "websocket") {
        return json(
          {
            ok: false,
            error: { code: "upgrade_required", message: "Connect with a WebSocket upgrade." },
          },
          426,
        );
      }
      headers.set("upgrade", "websocket");
      return stub.fetch(new Request(new URL("/ws", url.origin), { headers }));
    }

    // route.kind === "mcp"
    if (
      decision.identity.via === "access-jwt" &&
      canListAllDevices(decision.identity, env.RELAY_MCP_LIST_DEVICES_CLIENT_ID)
    ) {
      headers.set("x-relay-list-all-devices", "1");
    }
    const body = await request.text();
    if (new TextEncoder().encode(body).length > MAX_MCP_BODY_BYTES) {
      return json({ ok: false, error: { code: "body_too_large", message: "Max 1 MiB." } }, 413);
    }
    headers.set("content-type", "application/json");
    return stub.fetch(
      new Request(new URL("/mcp", url.origin), { method: "POST", headers, body }),
    );
  },
};

function asciiLower(value: string): string {
  return value.replace(/[A-Z]/g, (letter) => letter.toLowerCase());
}

function canListAllDevices(
  identity: { clientId: string; email?: string; subject?: string },
  configured: string | undefined,
): boolean {
  return (configured ?? "").split(",").some((part) => {
    const entry = part.trim();
    if (entry.startsWith("email:")) {
      return identity.email !== undefined &&
        asciiLower(identity.email) === asciiLower(entry.slice("email:".length));
    }
    if (entry.startsWith("sub:")) {
      return identity.subject === entry.slice("sub:".length);
    }
    return entry === identity.clientId;
  });
}

function json(
  body: Record<string, unknown>,
  status: number,
  extraHeaders: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8", ...extraHeaders },
  });
}
