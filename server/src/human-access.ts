import { createAccessJwtVerifier, parseAccessJwt } from "./access-jwt.js";
import { JWT_HEADER, type AccessJwtVerifier } from "./auth.js";

import { SUBJECT } from "./handoff/batch.js";
const verifiers = new Map<string, AccessJwtVerifier>();

export function humanAccessConfig(env: RelayEnv) {
  const team = env.ACCESS_TEAM_DOMAIN?.trim();
  const audience = env.ACCESS_AUD_HUMAN?.trim();
  const device = env.ACCESS_AUD_DEVICE?.trim();
  const mcp = env.ACCESS_AUD_MCP?.trim();
  const otherAudiences = [device, mcp, env.ACCESS_AUD_MUSE, env.ACCESS_AUD_DUET, env.ACCESS_AUD_DOTS];
  if (!team || !audience || !device || !mcp || device === mcp ||
      otherAudiences.some(other => other?.trim() === audience)) return;
  try {
    const origin = new URL(env.HANDOFF_ORIGIN ?? "");
    if (origin.protocol === "https:" && origin.origin === env.HANDOFF_ORIGIN) {
      return { team, audience, origin: origin.origin };
    }
  } catch {
    // Missing or invalid configuration leaves human routes disabled.
  }
}

export function hasExclusiveAudience(claim: unknown, audience: string): boolean {
  return claim === audience || (Array.isArray(claim) && claim.length === 1 && claim[0] === audience);
}

export async function authenticateHuman(request: Request, config: NonNullable<ReturnType<typeof humanAccessConfig>>):
  Promise<{ subject: string } | { status: 401 | 403 }> {
  const jwt = request.headers.get(JWT_HEADER)?.trim();
  if (!jwt) return { status: 401 };
  const key = JSON.stringify([config.team, config.audience]);
  let verifier = verifiers.get(key);
  if (!verifier) {
    verifier = createAccessJwtVerifier({ teamDomain: config.team, audience: config.audience });
    verifiers.set(key, verifier);
  }
  try {
    const identity = await verifier(jwt);
    const { claims } = parseAccessJwt(jwt);
    if (hasExclusiveAudience(claims.aud, config.audience) && claims.common_name === undefined &&
        identity.email?.trim() && identity.subject && SUBJECT.test(identity.subject)) {
      return { subject: identity.subject };
    }
  } catch {
    // Authentication failures are deliberately indistinguishable.
  }
  return { status: 403 };
}
