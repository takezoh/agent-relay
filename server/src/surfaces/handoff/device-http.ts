import { parseAccessJwt } from "../../shared/auth/access-jwt.js";
import { accessConfigFromEnv, authenticateDevice, authInputFromEnv, JWT_HEADER } from "../../shared/auth/index.js";
import type { AccessConfig, AccessJwtVerifier } from "../../shared/auth/index.js";
import { hasExclusiveAudience } from "../../shared/identity.js";
import { readBody } from "../../shared/http-body.js";
import { handleJsonRpc, parseJsonRpcBody } from "../../adapters/mcp/jsonrpc.js";
import { errorToolResult, HANDOFF_TOOLS, okToolResult } from "../../adapters/mcp/relay.js";
import { isAgentId } from "../../contract/agent.js";
import { isHandoffOp } from "../../contract/frames.js";
import { handoffConfig } from "./http.js";
import { runHandoff } from "./mcp.js";

const headers = { "cache-control": "no-store" };

export async function handoffDeviceHttp(request: Request, url: URL, env: RelayEnv,
  verifierFor: (config: AccessConfig, audience: string) => AccessJwtVerifier): Promise<Response> {
  const config = handoffConfig(env);
  const access = accessConfigFromEnv(env);
  const clientId = env.HANDOFF_TOOLSMITH_CLIENT_ID;
  const agent = env.HANDOFF_TOOLSMITH_AGENT;
  if (!config || url.origin !== config.origin || !access || env.DEVICE_AUTH !== "access-jwt" ||
      !clientId || !isAgentId(agent) ||
      [env.ACCESS_AUD_MCP, env.ACCESS_AUD_HUMAN, env.ACCESS_AUD_MUSE, env.ACCESS_AUD_DUET, env.ACCESS_AUD_DOTS]
        .some(audience => audience?.trim() === access.device)) {
    return new Response(null, { status: 404, headers });
  }
  const device = await authenticateDevice({ headers: request.headers, ...authInputFromEnv(env),
    verifyAccessJwt: verifierFor(access, access.device) });
  if (!device.ok) return new Response(null, { status: device.status, headers });
  const jwt = request.headers.get(JWT_HEADER);
  if (!jwt) return new Response(null, { status: 401, headers });
  const { claims } = parseAccessJwt(jwt.trim());
  if (device.identity.clientId !== clientId || claims.common_name !== clientId ||
      claims.email || !hasExclusiveAudience(claims.aud, access.device)) {
    return new Response(null, { status: 403, headers });
  }
  if (request.method !== "POST") return new Response(null, { status: 405, headers: { ...headers, allow: "POST" } });
  if (request.headers.get("content-type")?.split(";")[0]?.trim().toLowerCase() !== "application/json") {
    return new Response(null, { status: 415, headers });
  }
  const body = await readBody(request, 4096);
  if (body === undefined) return new Response(null, { status: 413, headers });
  const parsed = parseJsonRpcBody(body);
  if (!parsed.ok) return Response.json(parsed.response, { headers });
  const response = await handleJsonRpc(parsed.message, {
    tools: HANDOFF_TOOLS,
    callTool: async (op, args) => {
      if (!isHandoffOp(op)) return errorToolResult({ code: "unknown_tool", message: "Unknown Handoff tool.", status: 400 });
      const result = await runHandoff(config, { kind: "local", device: device.identity.deviceId, agent }, op, args);
      return result.ok ? okToolResult(result.result) : errorToolResult(result.error);
    },
  });
  return response === null ? new Response(null, { status: 202, headers }) : Response.json(response, { headers });
}
