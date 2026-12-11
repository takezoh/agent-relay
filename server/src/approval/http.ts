import { authenticateDevice, authInputFromEnv, JWT_HEADER, accessConfigFromEnv } from "../auth.js";
import type { AccessConfig, AccessJwtVerifier } from "../auth.js";
import { parseAccessJwt } from "../access-jwt.js";
import { authenticateHuman, hasExclusiveAudience, humanAccessConfig } from "../human-access.js";
import { DEVICE_HEADER, HUMAN_HEADER, MAX_BODY, REQUEST_ID } from "./object.js";
import { readBody } from "../http-body.js";

export async function approvalHttp(request: Request, url: URL, env: RelayEnv,
  verifierFor: (config: AccessConfig, audience: string) => AccessJwtVerifier): Promise<Response> {
  const reply = await serve(request, url, env, verifierFor).catch(() => new Response(null, { status: 503 }));
  const response = new Response(reply.body, reply);
  response.headers.set("cache-control", "no-store");
  if (!response.headers.has("referrer-policy")) response.headers.set("referrer-policy", "no-referrer");
  response.headers.set("x-content-type-options", "nosniff");
  response.headers.set("x-frame-options", "DENY");
  return response;
}

async function serve(request: Request, url: URL, env: RelayEnv,
  verifierFor: (config: AccessConfig, audience: string) => AccessJwtVerifier): Promise<Response> {
  const config = humanAccessConfig(env);
  const namespace = env.DEVICE_APPROVALS;
  const approvalClientId = env.ACCESS_APPROVAL_CLIENT_ID?.trim();
  if (!config || !namespace || !approvalClientId || url.origin !== config.origin) return empty(404);
  const humanRoute = /^\/approval\/([^/]+)$/.exec(url.pathname);
  const machineRoute = /^\/device\/approvals\/([^/]+)(\/result)?$/.exec(url.pathname);
  const id = humanRoute?.[1] ?? machineRoute?.[1];
  if (!id || !REQUEST_ID.test(id)) return empty(404);

  let action: string;
  let headers: Headers;
  let body: string | undefined;
  if (humanRoute) {
    if (request.method !== "GET" && request.method !== "POST") return empty(405);
    const human = await authenticateHuman(request, config);
    if ("status" in human) return empty(human.status);
    headers = new Headers({ [HUMAN_HEADER]: human.subject });
    action = request.method === "GET" ? "view" : "decide";
    if (action === "decide") {
      if (request.headers.get("origin") !== config.origin) return empty(403);
      if (mediaType(request) !== "application/x-www-form-urlencoded") return empty(415);
      body = await readBody(request, 1024);
    }
  } else {
    const access = accessConfigFromEnv(env);
    if (!access || env.DEVICE_AUTH !== "access-jwt" ||
        [env.ACCESS_AUD_MUSE, env.ACCESS_AUD_DUET, env.ACCESS_AUD_DOTS].some(aud => aud?.trim() === access.device)) return empty(404);
    const device = await authenticateDevice({ headers: request.headers, ...authInputFromEnv(env),
      verifyAccessJwt: verifierFor(access, access.device) });
    if (!device.ok) return empty(device.status);
    const jwt = request.headers.get(JWT_HEADER)?.trim();
    if (!jwt) return empty(401);
    const { claims } = parseAccessJwt(jwt);
    if (!hasExclusiveAudience(claims.aud, access.device) || claims.email ||
        claims.common_name !== approvalClientId || device.identity.clientId !== approvalClientId) return empty(403);
    // This route scopes access to the service token itself. A caller-supplied host label is not a credential.
    headers = new Headers({ [DEVICE_HEADER]: device.identity.deviceId });
    if (machineRoute?.[2] && request.method === "GET") {
      action = "result";
    } else if (machineRoute?.[2] && request.method === "PUT") {
      action = "complete";
      if (mediaType(request) !== "text/plain") return empty(415);
      body = await readBody(request, MAX_BODY);
    } else if (!machineRoute?.[2] && request.method === "PUT") {
      action = "create";
      if (mediaType(request) !== "application/json") return empty(415);
      body = await readBody(request, MAX_BODY);
    } else {
      return empty(405);
    }
  }

  if (body === undefined && ["decide", "complete", "create"].includes(action)) return empty(413);
  const response = await namespace.get(namespace.idFromName(id)).fetch(
    `https://approval.internal/${action}/${id}`, { method: body === undefined ? "GET" : "POST", headers, body, redirect: "manual" },
  );
  return action === "create" && response.ok
    ? Response.json({ approvalUrl: `${config.origin}/approval/${id}` }, { status: response.status })
    : response;
}

const mediaType = (request: Request) => request.headers.get("content-type")?.split(";")[0]?.trim().toLowerCase();
const empty = (status: number) => new Response(null, { status });
