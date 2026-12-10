/**
 * Caller authentication for the relay Worker.
 *
 * Two kinds of caller reach the Worker through Cloudflare Access: a device
 * daemon on `/ws/device` (Service Token) and an MCP client of the Remote MCP
 * device on `/mcp/<agent_id>` (owner login). The credential is an Access JWT
 * (`Cf-Access-Jwt-Assertion`). The mode is explicit and the DEFAULT DENIES:
 *
 *   DEVICE_AUTH unset / "reject" -> every device request is refused (401)
 *   DEVICE_AUTH=stub             -> compare headers with DEVICE_AUTH_STUB_*
 *   DEVICE_AUTH=access-jwt       -> verify the JWT (JWKS, iss, aud, exp)
 *
 * In access-jwt mode the trusted audience depends on the route: `/ws/device` is
 * behind the Service Token application and `/mcp` behind the owner-login one,
 * so the Worker holds two AUDs (ACCESS_AUD_DEVICE / ACCESS_AUD_MCP) and neither
 * path is served until both are configured.
 *
 * The device id always comes from the verified credential, never from a frame
 * (design F10): `ws:<client id>`. The authentication mode is a property of the
 * whole deployment, so it is not part of the id. Several computers may share
 * one Service Token, so the daemon also sends a host name in `X-Relay-Host` on
 * `/ws/device`; it is folded into the id as `ws:<client id>:<host>`. The host
 * name is a label within one token, not a credential, so it is never read on
 * `/mcp`. On `/mcp` the identity only decides whether the caller may use the
 * Remote MCP device; the Agent is the path.
 */

/** A verified caller. */
export interface Principal {
  /** `ws:<client id>[:<host>]`; meaningful for `/ws/device` only. */
  deviceId: string;
  /** Access service token id (or user email / subject for a user token). */
  clientId: string;
  via: "stub" | "access-jwt";
}

/** Prefix of every device id derived from an Access credential on `/ws/device`. */
export const DEVICE_ID_PREFIX = "ws";

export type DeviceAuthMode = "reject" | "stub" | "access-jwt";

export interface DeviceAuthConfig {
  stubClientId?: string;
  stubClientSecret?: string;
}

/** Which Access application guards a route; each has its own AUD. */
export type AccessAudienceKind = "device" | "mcp";

/** Everything the Access JWT verifier needs, per application. */
export interface AccessConfig {
  teamDomain: string;
  /** AUD of the application in front of `/ws/device` (Service Token). */
  device: string;
  /** AUD of the application in front of `/mcp` (owner login). */
  mcp: string;
}

/**
 * All three values are required: with only one AUD set, half the deployment
 * would look authenticated while the other Access application is missing, so
 * `access-jwt` mode refuses everything until the setup is complete.
 */
export function accessConfigFromEnv(
  env: Pick<RelayEnv, "ACCESS_TEAM_DOMAIN" | "ACCESS_AUD_DEVICE" | "ACCESS_AUD_MCP">,
): AccessConfig | undefined {
  const teamDomain = (env.ACCESS_TEAM_DOMAIN ?? "").trim();
  const device = (env.ACCESS_AUD_DEVICE ?? "").trim();
  const mcp = (env.ACCESS_AUD_MCP ?? "").trim();
  if (teamDomain === "" || device === "" || mcp === "") return undefined;
  return { teamDomain, device, mcp };
}

/**
 * Verifies a `Cf-Access-Jwt-Assertion` value and returns the identity it
 * proves. `src/access-jwt.ts` is the production implementation; tests inject
 * their own to keep the auth matrix readable.
 */
interface VerifiedAccessIdentity {
  clientId: string;
  via: "access-jwt";
  email?: string;
  subject?: string;
}

export type AccessJwtVerifier = (jwt: string) => Promise<VerifiedAccessIdentity>;

export type DeviceAuthDecision =
  | { ok: true; identity: Principal & Pick<VerifiedAccessIdentity, "email" | "subject"> }
  | { ok: false; status: number; code: string; message: string };

/** Stable host name of the computer running the daemon (device route only). */
export const HOST_HEADER = "x-relay-host";
/** RFC 1123 label style: letters, digits, '.', '_' or '-'; 1-63 characters. */
const HOST_NAME_PATTERN = /^[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$/;

export const CLIENT_ID_HEADER = "cf-access-client-id";
export const CLIENT_SECRET_HEADER = "cf-access-client-secret";
export const JWT_HEADER = "cf-access-jwt-assertion";

export const DEFAULT_MODE: DeviceAuthMode = "reject";

export type HeaderSource = Headers | Record<string, string | undefined> | undefined;

export function readHeader(headers: HeaderSource, name: string): string {
  if (!headers) return "";
  if (typeof (headers as Headers).get === "function") {
    return (headers as Headers).get(name) ?? "";
  }
  const wanted = name.toLowerCase();
  for (const [key, value] of Object.entries(headers as Record<string, string | undefined>)) {
    if (key.toLowerCase() === wanted && typeof value === "string") return value;
  }
  return "";
}

export function readDeviceCredentials(headers: HeaderSource): {
  clientId: string;
  clientSecret: string;
  jwt: string;
} {
  return {
    clientId: readHeader(headers, CLIENT_ID_HEADER).trim(),
    clientSecret: readHeader(headers, CLIENT_SECRET_HEADER).trim(),
    jwt: readHeader(headers, JWT_HEADER).trim(),
  };
}

/** Length-independent comparison, so a wrong secret leaks no timing hint. */
export function constantTimeEqual(a: string, b: string): boolean {
  const left = typeof a === "string" ? a : "";
  const right = typeof b === "string" ? b : "";
  const length = Math.max(left.length, right.length);
  let diff = left.length ^ right.length;
  for (let i = 0; i < length; i += 1) {
    diff |= (left.charCodeAt(i) || 0) ^ (right.charCodeAt(i) || 0);
  }
  return diff === 0;
}

export function normaliseMode(value: unknown): DeviceAuthMode {
  if (value === "stub" || value === "access-jwt") return value;
  return DEFAULT_MODE;
}

/**
 * Lower-cases and checks a host name. Lower-casing keeps the id stable across
 * `DESKTOP-X` and `desktop-x`, and the pattern keeps ':' and spaces out of the id.
 */
export function normaliseHostName(raw: string): { ok: true; value: string } | { ok: false } {
  const value = raw.trim().toLowerCase();
  return HOST_NAME_PATTERN.test(value) ? { ok: true, value } : { ok: false };
}

/** The device id for a verified client, with the host folded in when one was sent. */
export function deviceIdFor(clientId: string, host?: string): string {
  const base = `${DEVICE_ID_PREFIX}:${clientId}`;
  return host === undefined ? base : `${base}:${host}`;
}

export interface AuthenticateInput {
  headers: HeaderSource;
  /** Raw `X-Relay-Host` value; pass it only for `/ws/device`. */
  host?: string;
  mode?: unknown;
  config?: DeviceAuthConfig;
  verifyAccessJwt?: AccessJwtVerifier;
}

export async function authenticateDevice(input: AuthenticateInput): Promise<DeviceAuthDecision> {
  const mode = normaliseMode(input.mode);
  const config = input.config ?? {};

  if (mode === "reject") {
    return deny(
      401,
      "device_auth_unconfigured",
      "Device authentication is not configured. Set DEVICE_AUTH only after Cloudflare Access (Service Token) is in place.",
    );
  }

  let host: string | undefined;
  const rawHost = (input.host ?? "").trim();
  if (rawHost !== "") {
    const parsed = normaliseHostName(rawHost);
    if (!parsed.ok) {
      return deny(
        400,
        "invalid_device_host",
        `${HOST_HEADER} must be 1-63 letters, digits, '.', '_' or '-', starting and ending with a letter or digit.`,
      );
    }
    host = parsed.value;
  }

  if (mode === "stub") {
    const { clientId, clientSecret } = readDeviceCredentials(input.headers);
    if (!clientId || !clientSecret) {
      return deny(
        401,
        "missing_device_credentials",
        `Send ${CLIENT_ID_HEADER} and ${CLIENT_SECRET_HEADER}.`,
      );
    }
    const wantId = (config.stubClientId ?? "").trim();
    const wantSecret = (config.stubClientSecret ?? "").trim();
    if (!wantId || !wantSecret) {
      return deny(
        401,
        "device_auth_unconfigured",
        "DEVICE_AUTH=stub needs DEVICE_AUTH_STUB_CLIENT_ID and DEVICE_AUTH_STUB_CLIENT_SECRET.",
      );
    }
    const idOk = constantTimeEqual(clientId, wantId);
    const secretOk = constantTimeEqual(clientSecret, wantSecret);
    if (!idOk || !secretOk) {
      return deny(403, "invalid_device_credentials", "Unknown service token.");
    }
    return { ok: true, identity: { deviceId: deviceIdFor(clientId, host), clientId, via: "stub" } };
  }

  // mode === "access-jwt"
  const verifier = input.verifyAccessJwt;
  if (typeof verifier !== "function") {
    return deny(
      401,
      "device_auth_unconfigured",
      "DEVICE_AUTH=access-jwt needs ACCESS_TEAM_DOMAIN, ACCESS_AUD_DEVICE and ACCESS_AUD_MCP. Refusing until all three are set.",
    );
  }
  const { jwt } = readDeviceCredentials(input.headers);
  if (!jwt) {
    return deny(401, "missing_access_jwt", `Send ${JWT_HEADER}.`);
  }
  try {
    const identity = await verifier(jwt);
    if (!identity || typeof identity.clientId !== "string" || identity.clientId === "") {
      return deny(403, "invalid_access_jwt", "Access JWT carries no service token id.");
    }
    return {
      ok: true,
      identity: {
        deviceId: deviceIdFor(identity.clientId, host),
        ...identity,
      },
    };
  } catch (error) {
    return deny(
      403,
      "invalid_access_jwt",
      error instanceof Error ? error.message : "Access JWT verification failed.",
    );
  }
}

function deny(status: number, code: string, message: string): DeviceAuthDecision {
  return { ok: false, status, code, message };
}

/** Worker `env` -> auth inputs, so the entry point has no stringly-typed reads. */
export function authInputFromEnv(env: RelayEnv): {
  mode: string | undefined;
  config: DeviceAuthConfig;
} {
  return {
    mode: env.DEVICE_AUTH,
    config: {
      stubClientId: env.DEVICE_AUTH_STUB_CLIENT_ID,
      stubClientSecret: env.DEVICE_AUTH_STUB_CLIENT_SECRET,
    },
  };
}
