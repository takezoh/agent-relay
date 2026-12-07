/**
 * Cloudflare Access JWT verification (real: JWKS + RS256 + iss/aud/exp).
 *
 * Access puts either `Cf-Access-Jwt-Assertion` (when the request already passed
 * the Access proxy) on the request. The token is a JWT signed by the team's
 * Access keys:
 *
 *   GET https://<team>.cloudflareaccess.com/cdn-cgi/access/certs   -> { keys: [...] }
 *
 * For a Service Token, `common_name` holds the Access client id (the device
 * identity used for scoping). For a user token, `email` does; both are accepted
 * because the Mode decision (which callers are allowed at all) is separate.
 *
 * Keys come from configuration only (team domain + AUD); nothing is committed.
 */

import type { AccessJwtVerifier } from "./core/auth.js";

export interface AccessJwtVerifierOptions {
  /** <team>.cloudflareaccess.com — a scheme and trailing slash are tolerated. */
  teamDomain: string;
  /** Access application audience tag (ACCESS_AUD_DEVICE or ACCESS_AUD_MCP). */
  audience: string;
  /** Override for tests; defaults to https://<teamDomain>/cdn-cgi/access/certs. */
  certsUrl?: string;
  fetcher?: typeof fetch;
  now?: () => number;
  cacheTtlMs?: number;
  clockSkewSeconds?: number;
}

export interface AccessClaims {
  iss?: string;
  aud?: string | string[];
  exp?: number;
  iat?: number;
  nbf?: number;
  sub?: string;
  email?: string;
  common_name?: string;
  type?: string;
}

interface Jwk extends JsonWebKey {
  kid?: string;
}

interface JwksCacheEntry {
  keys: Jwk[];
  fetchedAt: number;
}

/** Shared so repeated requests (and repeated verifiers) reuse one JWKS fetch. */
const jwksCache = new Map<string, JwksCacheEntry>();

export const DEFAULT_CACHE_TTL_MS = 5 * 60 * 1000;
export const DEFAULT_CLOCK_SKEW_SECONDS = 30;

export class AccessJwtError extends Error {
  readonly code: string;

  constructor(code: string, message: string) {
    super(message);
    this.name = "AccessJwtError";
    this.code = code;
  }
}

export function accessCertsUrl(teamDomain: string): string {
  const trimmed = teamDomain.trim().replace(/\/+$/, "");
  const withScheme = /^https?:\/\//i.test(trimmed) ? trimmed : `https://${trimmed}`;
  return `${withScheme}/cdn-cgi/access/certs`;
}

export function accessIssuer(teamDomain: string): string {
  const trimmed = teamDomain.trim().replace(/\/+$/, "");
  return /^https?:\/\//i.test(trimmed) ? trimmed : `https://${trimmed}`;
}

function decodeBase64Url(value: string): Uint8Array {
  const normalised = value.replace(/-/g, "+").replace(/_/g, "/");
  const padded = normalised + "=".repeat((4 - (normalised.length % 4)) % 4);
  const binary = atob(padded);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

function decodeJsonSegment<T>(segment: string, label: string): T {
  try {
    const text = new TextDecoder().decode(decodeBase64Url(segment));
    const parsed: unknown = JSON.parse(text);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      throw new Error("not an object");
    }
    return parsed as T;
  } catch {
    throw new AccessJwtError("malformed_token", `Access JWT ${label} is not base64url JSON.`);
  }
}

export interface ParsedJwt {
  header: { alg?: string; kid?: string; typ?: string };
  claims: AccessClaims;
  signingInput: Uint8Array;
  signature: Uint8Array;
}

export function parseAccessJwt(jwt: string): ParsedJwt {
  const parts = jwt.split(".");
  if (parts.length !== 3) {
    throw new AccessJwtError("malformed_token", "Access JWT must have three segments.");
  }
  const [rawHeader, rawPayload, rawSignature] = parts as [string, string, string];
  const header = decodeJsonSegment<{ alg?: string; kid?: string; typ?: string }>(
    rawHeader,
    "header",
  );
  if (header.alg !== "RS256") {
    throw new AccessJwtError("unsupported_algorithm", `Access JWT alg must be RS256, got ${String(header.alg)}.`);
  }
  if (typeof header.kid !== "string" || header.kid === "") {
    throw new AccessJwtError("missing_key_id", "Access JWT header carries no kid.");
  }
  return {
    header,
    claims: decodeJsonSegment<AccessClaims>(rawPayload, "payload"),
    signingInput: new TextEncoder().encode(`${rawHeader}.${rawPayload}`),
    signature: decodeBase64Url(rawSignature),
  };
}

export function validateAccessClaims(input: {
  claims: AccessClaims;
  issuer: string;
  audience: string;
  nowSeconds: number;
  clockSkewSeconds?: number;
}): void {
  const { claims, issuer, audience } = input;
  const skew = input.clockSkewSeconds ?? DEFAULT_CLOCK_SKEW_SECONDS;

  if (claims.iss !== issuer) {
    throw new AccessJwtError("wrong_issuer", `Access JWT iss is not ${issuer}.`);
  }
  const audiences = Array.isArray(claims.aud)
    ? claims.aud
    : typeof claims.aud === "string"
      ? [claims.aud]
      : [];
  if (!audiences.includes(audience)) {
    throw new AccessJwtError("wrong_audience", "Access JWT aud does not include the application AUD for this path.");
  }
  if (typeof claims.exp !== "number" || !Number.isFinite(claims.exp)) {
    throw new AccessJwtError("malformed_token", "Access JWT carries no exp.");
  }
  if (input.nowSeconds > claims.exp + skew) {
    throw new AccessJwtError("expired_token", "Access JWT has expired.");
  }
  if (typeof claims.nbf === "number" && input.nowSeconds + skew < claims.nbf) {
    throw new AccessJwtError("not_yet_valid", "Access JWT is not valid yet.");
  }
}

async function fetchJwks(input: {
  certsUrl: string;
  fetcher: typeof fetch;
  cacheTtlMs: number;
  force: boolean;
}): Promise<Jwk[]> {
  const cached = jwksCache.get(input.certsUrl);
  const fresh =
    cached !== undefined && Date.now() - cached.fetchedAt < input.cacheTtlMs;
  if (cached && fresh && !input.force) return cached.keys;

  let response: Response;
  try {
    response = await input.fetcher(input.certsUrl, {
      headers: { accept: "application/json" },
    });
  } catch (error) {
    throw new AccessJwtError(
      "jwks_unreachable",
      `Could not fetch Access certs: ${error instanceof Error ? error.message : "network error"}`,
    );
  }
  if (!response.ok) {
    throw new AccessJwtError("jwks_unreachable", `Access certs returned HTTP ${response.status}.`);
  }
  const body = (await response.json()) as { keys?: unknown };
  const keys = Array.isArray(body.keys) ? (body.keys as Jwk[]) : [];
  if (keys.length === 0) {
    throw new AccessJwtError("jwks_empty", "Access certs contained no keys.");
  }
  jwksCache.set(input.certsUrl, { keys, fetchedAt: Date.now() });
  return keys;
}

/** Test hook: forget cached JWKS so a test can swap keys. */
export function clearAccessJwksCache(): void {
  jwksCache.clear();
}

export function createAccessJwtVerifier(options: AccessJwtVerifierOptions): AccessJwtVerifier {
  const teamDomain = options.teamDomain;
  const audience = options.audience;
  const certsUrl = options.certsUrl ?? accessCertsUrl(teamDomain);
  const issuer = accessIssuer(teamDomain);
  const fetcher = options.fetcher ?? ((input: RequestInfo | URL, init?: RequestInit) => fetch(input, init));
  const now = options.now ?? (() => Date.now());
  const cacheTtlMs = options.cacheTtlMs ?? DEFAULT_CACHE_TTL_MS;
  const clockSkewSeconds = options.clockSkewSeconds ?? DEFAULT_CLOCK_SKEW_SECONDS;

  return async (jwt: string) => {
    const parsed = parseAccessJwt(jwt);
    validateAccessClaims({
      claims: parsed.claims,
      issuer,
      audience,
      nowSeconds: Math.floor(now() / 1000),
      clockSkewSeconds,
    });

    const jwk = await findKey({
      certsUrl,
      fetcher,
      cacheTtlMs,
      kid: parsed.header.kid ?? "",
    });
    const key = await crypto.subtle.importKey(
      "jwk",
      { ...jwk, alg: "RS256", ext: true },
      { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" },
      false,
      ["verify"],
    );
    const valid = await crypto.subtle.verify(
      "RSASSA-PKCS1-v1_5",
      key,
      parsed.signature,
      parsed.signingInput,
    );
    if (!valid) {
      throw new AccessJwtError("bad_signature", "Access JWT signature does not verify.");
    }

    const clientId =
      (typeof parsed.claims.common_name === "string" && parsed.claims.common_name.trim()) ||
      (typeof parsed.claims.email === "string" && parsed.claims.email.trim()) ||
      (typeof parsed.claims.sub === "string" && parsed.claims.sub.trim()) ||
      "";
    if (!clientId) {
      throw new AccessJwtError(
        "no_identity",
        "Access JWT carries no common_name, email or sub to identify the caller.",
      );
    }
    const { email, sub } = parsed.claims;
    return {
      clientId,
      via: "access-jwt",
      ...(typeof email === "string" && email ? { email } : {}),
      ...(typeof sub === "string" && sub ? { subject: sub } : {}),
    };
  };
}

async function findKey(input: {
  certsUrl: string;
  fetcher: typeof fetch;
  cacheTtlMs: number;
  kid: string;
}): Promise<Jwk> {
  let keys = await fetchJwks({
    certsUrl: input.certsUrl,
    fetcher: input.fetcher,
    cacheTtlMs: input.cacheTtlMs,
    force: false,
  });
  let found = keys.find((key) => key.kid === input.kid);
  if (!found) {
    // Key rotation: refetch once before refusing.
    keys = await fetchJwks({
      certsUrl: input.certsUrl,
      fetcher: input.fetcher,
      cacheTtlMs: input.cacheTtlMs,
      force: true,
    });
    found = keys.find((key) => key.kid === input.kid);
  }
  if (!found) {
    throw new AccessJwtError("unknown_key", "Access JWT kid is not in the team JWKS.");
  }
  return found;
}
