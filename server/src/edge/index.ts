/**
 * Worker entry.
 *
 * Order is deliberate: route (pure) -> check the settings -> authenticate the
 * caller -> hand the request to a Durable Object.
 *
 *   /device/ws       a daemon (Service Token) -> the MessageRouter, as a device
 *   /<device>/mcp   an MCP client of that device (owner login)
 *   /<device>/mcp   Muse, Duet or Dots (device-specific owner login)
 *
 * The Worker never reads a device identity from the caller: it derives it from
 * the verified credential and passes it in `x-relay-device` (design F10).
 */

import {
  accessConfigFromEnv,
  authenticateDevice,
  authInputFromEnv,
  HOST_HEADER,
  normaliseMode,
  type AccessConfig,
  type AccessJwtVerifier,
} from "../shared/auth/index.js";
import { createAccessJwtVerifier } from "../shared/auth/access-jwt.js";
import { readSettings, settingsProblems } from "../shared/settings.js";
import { DEVICE_HEADER, PRINCIPAL_HEADER, ROUTER_NAME } from "../router/client.js";
import { MAX_MCP_BODY_BYTES, MCP_AGENT_HEADER, MCP_DEVICE_HEADER, MCP_OWNER_HEADER, REMOTE_MCP_NAME } from "../mounts/mcp/host.js";
import { dotsOwnerAllowed, sha256 } from "../devices/dots/index.js";
import { transferHttp } from "../surfaces/transfers/http.js";
import { healthBody, matchRoute } from "./routing.js";
import { parseDeviceFrame } from "../contract/frames.js";
import { carriesOverHttp } from "../router/domain/policy.js";

/** A delivery is one frame; it carries no attachments. */
const MAX_DEVICE_FRAME_BYTES = 64 * 1024;
import "../surfaces/handoff/extension.js";
import { handoffHttp } from "../surfaces/handoff/http.js";
import { handoffDeviceHttp } from "../surfaces/handoff/device-http.js";
import { MCP_SUBJECT_HEADER } from "../surfaces/handoff/mcp.js";

export { MessageRouter } from "../router/worker/durable-object.js";
export { RemoteMcpDevice } from "../mounts/mcp/host.js";
export { Handoff } from "../surfaces/handoff/object.js";

// Not exported: the Workers runtime treats every named export of the entry
// module as a handler and refuses to start when it finds a plain value.
const VERSION = "0.3.0";

const verifiers = new Map<string, AccessJwtVerifier>();

/**
 * Access verification is per route. Each application uses its own audience.
 */
function accessVerifierFor(config: AccessConfig, audience: string): AccessJwtVerifier {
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
    if (url.pathname === "/handoff" || url.pathname.startsWith("/handoff/")) return handoffHttp(request, url, env);
    if (url.pathname === "/device/handoff/mcp") return handoffDeviceHttp(request, url, env, accessVerifierFor);
    const transfer = /^\/cap\/transfers\/(tr_[a-f0-9]{32})(?:\/chunks\/(-?\d+))?$/.exec(url.pathname);
    if (transfer) {
      if (url.protocol !== "https:" && !/^http:\/\/(localhost|127\.0\.0\.1|\[::1\])(:\d+)?$/.test(env.RELAY_PUBLIC_ORIGIN)) {
        return json({error:{code:"https_required"}},400);
      }
      return transferHttp(request,env,_ctx,transfer[1]!,transfer[2]);
    }
    const route = matchRoute({ method: request.method, path: url.pathname });

    if (route.kind === "error") return json({ ok: false, error: { code: route.code, message: route.message } }, route.status);
    if (route.kind === "health") {
      return json(
        healthBody({ version: VERSION, now: new Date().toISOString(), deviceAuthMode: normaliseMode(env.DEVICE_AUTH) }),
        200,
      );
    }

    // Fail closed on settings that break a guarantee (config.ts).
    const problems = settingsProblems(readSettings(env));
    if (problems.length > 0) {
      return json({ ok: false, error: { code: "invalid_configuration", message: problems.join(" ") } }, 500);
    }

    const accessConfig = accessConfigFromEnv(env);
    const dedicated = {
      muse: env.ACCESS_AUD_MUSE?.trim(),
      duet: env.ACCESS_AUD_DUET?.trim(),
      dots: env.ACCESS_AUD_DOTS?.trim(),
    };
    const audience = route.kind === "dedicated-mcp" ? dedicated[route.device]
      : route.kind === "device-ws" || route.kind === "device-frames" || route.kind === "device-tools-declaration" ? accessConfig?.device : undefined;
    const audiences = [accessConfig?.device, env.ACCESS_AUD_MCP?.trim(), ...Object.values(dedicated)].filter(Boolean);
    const dedicatedMisconfigured = route.kind === "dedicated-mcp" &&
      (!audience || audiences.filter((value) => value === audience).length !== 1);
    if (dedicatedMisconfigured && normaliseMode(env.DEVICE_AUTH) === "access-jwt") {
      return json({ ok: false, error: { code: "device_auth_unconfigured", message: "Configure a unique Access audience for this endpoint." } }, 401);
    }
    const verifyAccessJwt = accessConfig && audience
      ? accessVerifierFor(accessConfig, audience)
      : undefined;
    const decision = await authenticateDevice({
      headers: request.headers,
      // The host name is a device label, read on the device routes, so a device
      // keeps its id whether it holds a socket or speaks HTTP.
      ...(route.kind === "device-ws" || route.kind === "device-frames" || route.kind === "device-tools-declaration"
        ? { host: request.headers.get(HOST_HEADER) ?? undefined }
        : {}),
      ...authInputFromEnv(env),
      ...(verifyAccessJwt ? { verifyAccessJwt } : {}),
    });
    if (!decision.ok) {
      return json({ ok: false, error: { code: decision.code, message: decision.message } }, decision.status, {
        "www-authenticate": `Bearer realm="agent-relay", error="${decision.code}"`,
      });
    }

    if (route.kind === "device-tools-declaration") {
      const raw = await request.text();
      if (new TextEncoder().encode(raw).length > MAX_DEVICE_FRAME_BYTES) {
        return json({ ok: false, error: { code: "body_too_large", message: "Max 64 KiB." } }, 413);
      }
      const namespace = env.RELAY_ROUTER;
      if (!namespace || typeof namespace.idFromName !== "function") return unbound("RELAY_ROUTER");
      const stub = namespace.get(namespace.idFromName(ROUTER_NAME));
      return stub.fetch(
        new Request(new URL("/tools", url.origin), {
          method: request.method,
          headers: {
            [DEVICE_HEADER]: decision.identity.deviceId,
            [PRINCIPAL_HEADER]: "machine",
            "content-type": "application/json",
          },
          ...(request.method === "PUT" ? { body: raw } : {}),
        }),
      );
    }

    if (route.kind === "device-frames") {
      // One frame, no connection: the edge decides the shape, the router decides
      // what it means. The device id comes from the credential, never the body.
      const raw = await request.text();
      if (new TextEncoder().encode(raw).length > MAX_DEVICE_FRAME_BYTES) {
        return json({ ok: false, error: { code: "body_too_large", message: "Max 64 KiB." } }, 413);
      }
      const parsed = parseDeviceFrame(raw);
      if (!parsed.ok) {
        return json({ ok: false, error: { code: parsed.code, message: parsed.message } }, 400);
      }
      if (!carriesOverHttp(parsed.frame.type)) {
        return json({ ok: false, error: { code: "frame_not_delivered_over_http", message: "Only a call may be delivered over HTTP." } }, 400);
      }
      const namespace = env.RELAY_ROUTER;
      if (!namespace || typeof namespace.idFromName !== "function") return unbound("RELAY_ROUTER");
      const stub = namespace.get(namespace.idFromName(ROUTER_NAME));
      return stub.fetch(
        new Request(new URL("/inbound", url.origin), {
          method: "POST",
          headers: { [DEVICE_HEADER]: decision.identity.deviceId, [PRINCIPAL_HEADER]: "machine", "content-type": "application/json" },
          body: raw,
        }),
      );
    }

    if (route.kind === "device-ws") {
      if (decision.identity.clientId === env.HANDOFF_TOOLSMITH_CLIENT_ID) return new Response(null, { status: 403 });
      if ((request.headers.get("upgrade") ?? "").toLowerCase() !== "websocket") {
        return json({ ok: false, error: { code: "upgrade_required", message: "Connect with a WebSocket upgrade." } }, 426);
      }
      const namespace = env.RELAY_ROUTER;
      if (!namespace || typeof namespace.idFromName !== "function") return unbound("RELAY_ROUTER");
      const stub = namespace.get(namespace.idFromName(ROUTER_NAME));
      const headers = new Headers({ upgrade: "websocket", [DEVICE_HEADER]: decision.identity.deviceId, [PRINCIPAL_HEADER]: "machine" });
      return stub.fetch(new Request(new URL("/ws", url.origin), { headers }));
    }

    const agentId = route.device;
    const profile = route.device;
    const owner = decision.identity.subject ?? (decision.identity.via === "stub" ? decision.identity.clientId : "");
    if (profile === "dots" && !dotsOwnerAllowed(env, owner)) {
      return json({ ok: false, error: { code: "forbidden", message: "Dots access is unavailable for this principal." } }, 403);
    }
    const body = await request.text();
    if (new TextEncoder().encode(body).length > MAX_MCP_BODY_BYTES) {
      return json({ ok: false, error: { code: "body_too_large", message: "Max 1 MiB." } }, 413);
    }
    const devices = env.REMOTE_MCP;
    if (!devices || typeof devices.idFromName !== "function") return unbound("REMOTE_MCP");
    const deviceName = profile === "dots" ? `dots:${await sha256(owner)}` : profile === "duet" ? "duet" : REMOTE_MCP_NAME;
    const device = devices.get(devices.idFromName(deviceName));
    return device.fetch(
      new Request(new URL(`/mcp/${agentId}`, url.origin), {
        method: "POST",
        headers: {
          "content-type": "application/json",
          [MCP_AGENT_HEADER]: agentId,
          [MCP_DEVICE_HEADER]: deviceName,
          ...(decision.identity.subject ? { [MCP_SUBJECT_HEADER]: decision.identity.subject } : {}),
          ...(profile === "dots" ? { [MCP_OWNER_HEADER]: owner } : {}),
        },
        body,
      }),
    );
  },
};

function unbound(binding: string): Response {
  return json(
    {
      ok: false,
      error: {
        code: "binding_missing",
        message: `${binding} is not bound. The deployment is incomplete; no request was served.`,
      },
    },
    501,
  );
}

function json(body: Record<string, unknown>, status: number, extraHeaders: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8", ...extraHeaders },
  });
}
