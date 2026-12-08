import { afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";

import {
  AccessJwtError,
  clearAccessJwksCache,
  createAccessJwtVerifier,
  parseAccessJwt,
} from "../src/access-jwt.js";
import { reset } from "cloudflare:test";
import {
  BOT_DEVELOPER,
  callTool,
  connectDevice,
  deviceIdFor,
  fetchAs,
  openDeviceSocket,
  sayHello,
} from "./helpers.js";

const TEAM = "jwt-test.cloudflareaccess.com";
const AUD = "aud-jwt";
const KID = "test-kid-1";
const ORIGIN = `https://${TEAM}`;

interface JwkWithKid extends JsonWebKey {
  kid?: string;
}

interface KeyMaterial {
  privateKey: CryptoKey;
  jwk: JwkWithKid;
}

function b64url(data: Uint8Array | string): string {
  const bytes = typeof data === "string" ? new TextEncoder().encode(data) : data;
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function generateKey(kid: string): Promise<KeyMaterial> {
  const pair = (await crypto.subtle.generateKey(
    {
      name: "RSASSA-PKCS1-v1_5",
      modulusLength: 2048,
      publicExponent: new Uint8Array([1, 0, 1]),
      hash: "SHA-256",
    },
    true,
    ["sign", "verify"],
  )) as CryptoKeyPair;
  const jwk = (await crypto.subtle.exportKey("jwk", pair.publicKey)) as JwkWithKid;
  jwk.kid = kid;
  jwk.alg = "RS256";
  jwk.use = "sig";
  return { privateKey: pair.privateKey, jwk };
}

async function signToken(
  key: KeyMaterial,
  claims: Record<string, unknown>,
  options: { kid?: string; alg?: string } = {},
): Promise<string> {
  const header = { alg: options.alg ?? "RS256", kid: options.kid ?? KID, typ: "JWT" };
  const signingInput = `${b64url(JSON.stringify(header))}.${b64url(JSON.stringify(claims))}`;
  const signature = await crypto.subtle.sign(
    "RSASSA-PKCS1-v1_5",
    key.privateKey,
    new TextEncoder().encode(signingInput),
  );
  return `${signingInput}.${b64url(new Uint8Array(signature))}`;
}

function claimsAt(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  const now = Math.floor(Date.now() / 1000);
  return {
    iss: ORIGIN,
    aud: [AUD],
    iat: now,
    nbf: now - 1,
    exp: now + 300,
    common_name: "service-token-1",
    type: "app",
    ...overrides,
  };
}

/**
 * Outbound fetch is patched in the test isolate: the Worker under test shares
 * the isolate, so this stands in for the Access JWKS endpoint without touching
 * the network. `@cloudflare/vitest-plugin` 1.10.3 no longer exports `fetchMock`.
 */
type OutboundHandler = (url: string) => Response;

const outbound = new Map<string, OutboundHandler>();
let originalFetch: typeof fetch;

function patchOutbound(): void {
  originalFetch = globalThis.fetch;
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url =
      typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    for (const [prefix, handler] of outbound) {
      if (url.startsWith(prefix)) return Promise.resolve(handler(url));
    }
    return originalFetch(input, init);
  }) as typeof fetch;
}

function mockJwks(keys: JwkWithKid[], origin = ORIGIN): void {
  outbound.set(origin, () =>
    new Response(JSON.stringify({ keys }), {
      status: 200,
      headers: { "content-type": "application/json" },
    }),
  );
}

function mockJwksFailure(status: number, origin = ORIGIN): void {
  outbound.set(origin, () => new Response("boom", { status }));
}

let primary: KeyMaterial;

beforeAll(async () => {
  primary = await generateKey(KID);
});

beforeEach(() => {
  clearAccessJwksCache();
  outbound.clear();
  patchOutbound();
});

afterEach(() => {
  globalThis.fetch = originalFetch;
  outbound.clear();
});

async function verifier() {
  return createAccessJwtVerifier({ teamDomain: TEAM, audience: AUD });
}

async function expectAccessError(promise: Promise<unknown>, code: string): Promise<void> {
  let caught: unknown;
  try {
    await promise;
    caught = undefined;
  } catch (error) {
    caught = error;
  }
  expect(caught, `expected rejection with ${code}`).toBeInstanceOf(AccessJwtError);
  expect((caught as AccessJwtError).code).toBe(code);
}

describe("Access JWT verification", () => {
  it("accepts a token signed by the team key and returns the service token id", async () => {
    mockJwks([primary.jwk]);
    const jwt = await signToken(primary, claimsAt());
    const identity = await (await verifier())(jwt);
    expect(identity).toEqual({ clientId: "service-token-1", via: "access-jwt" });
  });

  it("falls back to email, then sub, for a user token", async () => {
    mockJwks([primary.jwk]);
    const withEmail = await signToken(primary, claimsAt({ common_name: undefined, email: "a@b.c" }));
    expect((await (await verifier())(withEmail)).clientId).toBe("a@b.c");

    clearAccessJwksCache();
    mockJwks([primary.jwk]);
    const withSub = await signToken(
      primary,
      claimsAt({ common_name: undefined, email: undefined, sub: "user-uuid" }),
    );
    expect((await (await verifier())(withSub)).clientId).toBe("user-uuid");
  });

  it("rejects a wrong audience", async () => {
    mockJwks([primary.jwk]);
    const jwt = await signToken(primary, claimsAt({ aud: ["someone-else"] }));
    await expectAccessError((await verifier())(jwt), "wrong_audience");
  });

  it("rejects a wrong issuer", async () => {
    mockJwks([primary.jwk]);
    const jwt = await signToken(primary, claimsAt({ iss: "https://evil.example.com" }));
    await expectAccessError((await verifier())(jwt), "wrong_issuer");
  });

  it("rejects an expired token and a token that is not valid yet", async () => {
    mockJwks([primary.jwk]);
    const now = Math.floor(Date.now() / 1000);
    const expired = await signToken(primary, claimsAt({ exp: now - 120, iat: now - 600 }));
    await expectAccessError((await verifier())(expired), "expired_token");

    const future = await signToken(primary, claimsAt({ nbf: now + 600, exp: now + 900 }));
    await expectAccessError((await verifier())(future), "not_yet_valid");
  });

  it("rejects a bad signature even when the claims are valid", async () => {
    mockJwks([primary.jwk]);
    const impostor = await generateKey(KID);
    const jwt = await signToken(impostor, claimsAt(), { kid: KID });
    await expectAccessError((await verifier())(jwt), "bad_signature");
  });

  it("rejects a token whose signature was tampered with", async () => {
    mockJwks([primary.jwk]);
    const jwt = await signToken(primary, claimsAt());
    const tampered = `${jwt.slice(0, -4)}AAAA`;
    await expectAccessError((await verifier())(tampered), "bad_signature");
  });

  it("rejects unsupported algorithms and missing ids", async () => {
    mockJwks([primary.jwk]);
    await expectAccessError(
      (await verifier())(await signToken(primary, claimsAt(), { alg: "none" })),
      "unsupported_algorithm",
    );
    await expectAccessError((await verifier())("not-a-jwt"), "malformed_token");
  });

  it("refetches once for a rotated key and refuses unknown kids", async () => {
    mockJwks([primary.jwk]);
    const rotated = await generateKey("test-kid-2");
    const rotateJwt = await signToken(rotated, claimsAt(), { kid: "test-kid-2" });

    // First call warms the cache with the old key, then rotation is picked up.
    await (await verifier())(await signToken(primary, claimsAt()));
    mockJwks([primary.jwk, rotated.jwk]);
    expect((await (await verifier())(rotateJwt)).clientId).toBe("service-token-1");

    clearAccessJwksCache();
    mockJwks([primary.jwk]);
    const unknownKid = await signToken(primary, claimsAt(), { kid: "nope" });
    await expectAccessError((await verifier())(unknownKid), "unknown_key");
  });

  it("reports an unreachable or empty JWKS", async () => {
    mockJwksFailure(500);
    const jwt = await signToken(primary, claimsAt());
    await expectAccessError((await verifier())(jwt), "jwks_unreachable");

    clearAccessJwksCache();
    mockJwks([]);
    await expectAccessError((await verifier())(jwt), "jwks_empty");
  });

  it("parses the JWT segments without trusting them", async () => {
    const jwt = await signToken(primary, claimsAt());
    const parsed = parseAccessJwt(jwt);
    expect(parsed.header.kid).toBe(KID);
    expect(parsed.claims.iss).toBe(ORIGIN);
    expect(parsed.signature.length).toBeGreaterThan(0);
  });
});

describe("worker boundary with Access JWT", () => {
  const MCP_AUD = "aud-mcp";
  const DEVICE_AUD = "aud-device";
  // Both AUDs are required: /ws/device trusts the Service Token application,
  // /mcp the owner-login one.
  const accessEnv = {
    DEVICE_AUTH: "access-jwt" as const,
    ACCESS_TEAM_DOMAIN: TEAM,
    ACCESS_AUD_DEVICE: DEVICE_AUD,
    ACCESS_AUD_MCP: MCP_AUD,
  };

  function initializeRequest(headers: Record<string, string> = {}) {
    return {
      method: "POST",
      headers: { "content-type": "application/json", ...headers },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize" }),
    } satisfies RequestInit;
  }

  /** A GET without the upgrade header: past auth the Worker answers 426. */
  function deviceRequest(headers: Record<string, string> = {}) {
    return { method: "GET", headers } satisfies RequestInit;
  }

  it("accepts a valid Access JWT on /mcp", async () => {
    mockJwks([primary.jwk]);
    const jwt = await signToken(primary, claimsAt({ aud: [MCP_AUD] }));
    const response = await fetchAs("/mcp", initializeRequest({ "cf-access-jwt-assertion": jwt }), accessEnv);
    expect(response.status).toBe(200);
    const body = (await response.json()) as { result: { serverInfo: { name: string } } };
    expect(body.result.serverInfo.name).toBe("agent-relay");
  });

  it.each(["email", "sub"])("allows a DCR owner by %s to list all devices without granting admin access", async (claim) => {
    await reset();
    mockJwks([primary.jwk]);
    const owner = "owner@example.test";
    const subject = "Owner-Access-User";
    const allowlist = `email:${owner},sub:${subject}`;
    const config = { RELAY_MCP_LIST_DEVICES_CLIENT_ID: allowlist };
    const tokenFor = (identityClaims: Record<string, unknown>) =>
      signToken(primary, claimsAt({
        aud: [MCP_AUD], common_name: "different-dcr-client", ...identityClaims,
      }));
    const ownerJwt = await tokenFor(claim === "email"
      ? { email: owner.toUpperCase(), sub: "other-subject" }
      : { sub: subject });
    const ownerStub = { clientId: owner, envOverrides: { DEVICE_AUTH_STUB_CLIENT_ID: owner } };
    const a = await connectDevice();
    const b = await connectDevice(ownerStub);

    const tool = async (
      name: string,
      args: Record<string, unknown>,
      jwt: string,
      listClientId?: string,
    ) => {
      const response = await fetchAs("/mcp", {
        method: "POST",
        headers: {
          "cf-access-jwt-assertion": jwt,
          "x-relay-admin": "1",
          "x-relay-list-all-devices": "1",
          "x-relay-client": owner,
        },
        body: JSON.stringify({
          jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args },
        }),
      }, { ...accessEnv, RELAY_MCP_LIST_DEVICES_CLIENT_ID: listClientId });
      expect(response.status).toBe(200);
      const body = await response.json<{ result: { structuredContent: Record<string, unknown> } }>();
      return body.result.structuredContent;
    };

    try {
      await sayHello(a);
      await sayHello(b);
      b.close();
      await b.closed;

      expect(await tool("list_devices", {}, ownerJwt, allowlist)).toMatchObject({
        devices: [
          { device_id: deviceIdFor(owner), connected: false },
          { device_id: deviceIdFor(), connected: true },
        ],
      });
      for (const configured of [undefined, "", "  ", `sub:${subject.toLowerCase()}`]) {
        expect(await tool("list_devices", {}, ownerJwt, configured)).toMatchObject({ devices: [] });
      }
      const otherJwt = await tokenFor({ email: "other@example.test", sub: "other-subject" });
      expect(await tool("list_devices", {}, otherJwt, allowlist)).toMatchObject({ devices: [] });
      const serviceJwt = await tokenFor({ common_name: "service-token-1" });
      expect(await tool("list_devices", {}, serviceJwt, allowlist)).toMatchObject({ devices: [] });
      expect(await tool("list_devices", {}, serviceJwt, "service-token-1"))
        .toMatchObject({ devices: [{ device_id: deviceIdFor(owner) }, { device_id: deviceIdFor() }] });
      const stubOnly = await callTool("list_devices", {}, {
        ...ownerStub, envOverrides: { ...ownerStub.envOverrides, ...config },
      });
      expect(stubOnly.devices).toMatchObject([{ device_id: deviceIdFor(owner) }]);

      const target = { device_id: deviceIdFor() };
      expect(await tool("list_bots", target, ownerJwt, allowlist)).toMatchObject({
        error: { code: "device_not_visible" },
      });
      expect(await tool("send_message", {
        ...target, bot_id: BOT_DEVELOPER, body: "out of scope",
      }, ownerJwt, allowlist)).toMatchObject({ error: { code: "device_not_live" } });

      const sent = await callTool("send_message", { bot_id: BOT_DEVELOPER, body: "local" });
      expect(sent).toMatchObject({ accepted: true });
      const message = sent.message;
      if (!message || typeof message !== "object" || !("message_id" in message)) {
        throw new Error("send_message did not return a message ID");
      }
      const query = { message_id: message.message_id };
      expect(await tool("list_messages", {}, ownerJwt, allowlist)).toMatchObject({ messages: [] });
      for (const name of ["get_message", "get_message_status", "acknowledge"]) {
        expect(await tool(name, query, ownerJwt, allowlist)).toMatchObject({
          error: { code: "message_not_found" },
        });
      }
    } finally {
      a.close();
      b.close();
      await Promise.all([a.closed, b.closed]);
    }
  });

  it.each(["email", "sub"])("round-trips all tools as a DCR administrator matched by %s", async (claim) => {
    await reset();
    mockJwks([primary.jwk]);
    const config = {
      ...accessEnv,
      RELAY_MCP_ADMINS: "email:owner@example.test, sub:Owner-Sub-ID",
    };
    const deviceClientId = "windows-service-token";
    const target = { device_id: `access:${deviceClientId}` };
    const deviceJwt = await signToken(primary, claimsAt({ aud: [DEVICE_AUD], common_name: deviceClientId }));
    const dcrToken = (identity: { email: string; sub: string }) =>
      signToken(primary, claimsAt({ aud: [MCP_AUD], common_name: "dcr-oauth-client-id", ...identity }));
    const owner = await dcrToken(claim === "email"
      ? { email: "Owner@Example.test", sub: "owner-sub-id" }
      : { email: "other@example.test", sub: "Owner-Sub-ID" });
    const other = await dcrToken({ email: "other@example.test", sub: "owner-sub-id" });
    const service = await signToken(primary, claimsAt({ aud: [MCP_AUD], common_name: "other-service-token" }));

    async function tool(name: string, args: Record<string, unknown> = {}, jwt = owner) {
      const response = await fetchAs("/mcp", {
        method: "POST",
        headers: { "cf-access-jwt-assertion": jwt, "x-relay-admin": "1" },
        body: JSON.stringify({
          jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args },
        }),
      }, config);
      expect(response.status).toBe(200);
      const body = await response.json<{ result: { structuredContent: Record<string, unknown> } }>();
      return body.result.structuredContent;
    }

    const windows = openDeviceSocket(await fetchAs("/ws/device", {
      headers: { upgrade: "websocket", "cf-access-jwt-assertion": deviceJwt, "x-relay-admin": "1" },
    }, config));
    const laptop = await connectDevice();
    try {
      await sayHello(windows, undefined, { name: "Windows test device", platform: "windows" });
      await sayHello(laptop);
      const devices = await tool("list_devices");
      expect(devices.devices).toMatchObject([target, { device_id: deviceIdFor() }]);
      expect(await tool("list_bots", target)).toMatchObject({
        bots: expect.arrayContaining([expect.objectContaining({ ...target, bot_id: BOT_DEVELOPER, name: "Developer" })]),
      });

      const pending = tool("list_bots", { ...target, refresh: true });
      await windows.nextNewFrame((frame) => frame.type === "bots_refresh");
      windows.send({
        type: "bots_snapshot",
        observed_at: new Date().toISOString(),
        bots: [{ bot_id: BOT_DEVELOPER, name: "Refreshed Developer" }],
      });
      expect(await pending).toMatchObject({
        bots: [{ ...target, bot_id: BOT_DEVELOPER, name: "Refreshed Developer" }],
      });

      const request = { ...target, bot_id: BOT_DEVELOPER, body: "DCR test request" };
      for (const jwt of [other, service]) {
        expect(await tool("list_bots", target, jwt)).toMatchObject({
          error: { status: 403, code: "device_not_visible" },
        });
        expect(await tool("send_message", request, jwt)).toMatchObject({
          error: { status: 404, code: "device_not_live" },
        });
      }
      const sent = await tool("send_message", request);
      expect(sent).toMatchObject({ accepted: true, message: { ...target, message_id: expect.any(String) } });
      const dispatch = await windows.nextNewFrame((frame) => frame.type === "dispatch");
      const message = sent.message;
      if (!message || typeof message !== "object" || !("message_id" in message) ||
          typeof message.message_id !== "string") throw new Error("Missing request message ID");
      const requestId = message.message_id;
      expect(dispatch.message).toMatchObject({ message_id: requestId, body: request.body });
      windows.send({ type: "ack", stage: "daemon", message_id: requestId });
      await windows.nextNewFrame((frame) => frame.type === "ack_recorded" && frame.message_id === requestId);
      windows.send({
        type: "reply",
        request_id: requestId,
        orca_message_id: "orca_dcr_reply",
        kind: "reply",
        body: "DCR test reply",
        from_handle: "orca_session_id:test",
      });
      await windows.nextNewFrame((frame) => frame.type === "ack_recorded" && frame.state === "reply_received");

      expect(await tool("get_message_status", { message_id: requestId })).toMatchObject({
        state: "reply_received", has_reply: true, acks: { daemon_at: expect.any(String) },
      });
      const thread = { conversation: requestId, unread_only: true };
      const { messages } = await tool("list_messages", thread);
      expect(messages).toMatchObject([{ body: "DCR test reply", reply_to: requestId, read: false }]);
      const reply = Array.isArray(messages) ? messages[0] : undefined;
      if (!reply || typeof reply.message_id !== "string") throw new Error("Missing reply message ID");
      const replyQuery = { message_id: reply.message_id };
      expect(await tool("get_message", replyQuery)).toMatchObject({
        message: { ...replyQuery, read: false },
      });
      expect(await tool("acknowledge", replyQuery)).toMatchObject({ ...replyQuery, read: true });
      expect(await tool("list_messages", thread)).toMatchObject({ messages: [] });
      expect(await tool("get_message", replyQuery)).toMatchObject({ message: { read: true } });
    } finally {
      windows.close();
      laptop.close();
      await Promise.all([windows.closed, laptop.closed]);
    }
  });

  it("checks each path against its own application AUD", async () => {
    mockJwks([primary.jwk]);
    const deviceJwt = await signToken(primary, claimsAt({ aud: [DEVICE_AUD], email: "owner@example.test" }));
    const mcpJwt = await signToken(primary, claimsAt({ aud: [MCP_AUD] }));

    // /ws/device: the Service Token application is the only one that opens it.
    const deviceOk = await fetchAs(
      "/ws/device",
      deviceRequest({ "cf-access-jwt-assertion": deviceJwt }),
      accessEnv,
    );
    expect(deviceOk.status).toBe(426);
    const deviceBody = (await deviceOk.json()) as { error: { code: string } };
    expect(deviceBody.error.code).toBe("upgrade_required");

    const deviceWrongAud = await fetchAs(
      "/ws/device",
      deviceRequest({ "cf-access-jwt-assertion": mcpJwt }),
      accessEnv,
    );
    expect(deviceWrongAud.status).toBe(403);
    const wrongBody = (await deviceWrongAud.json()) as { error: { code: string } };
    expect(wrongBody.error.code).toBe("invalid_access_jwt");

    // /mcp: the owner-login application, and not the device one.
    const mcpWrongAud = await fetchAs(
      "/mcp",
      initializeRequest({ "cf-access-jwt-assertion": deviceJwt }),
      { ...accessEnv, RELAY_MCP_ADMINS: "email:owner@example.test" },
    );
    expect(mcpWrongAud.status).toBe(403);
    const mcpBody = (await mcpWrongAud.json()) as { error: { code: string; message: string } };
    expect(mcpBody.error.code).toBe("invalid_access_jwt");
    expect(mcpBody.error.message).toContain("aud");
  });

  it("refuses a missing, expired or unknown-audience JWT", async () => {
    mockJwks([primary.jwk]);
    const missing = await fetchAs("/mcp", initializeRequest(), accessEnv);
    expect(missing.status).toBe(401);

    const now = Math.floor(Date.now() / 1000);
    const expired = await signToken(primary, claimsAt({ aud: [MCP_AUD], exp: now - 120 }));
    const denied = await fetchAs(
      "/mcp",
      initializeRequest({ "cf-access-jwt-assertion": expired }),
      accessEnv,
    );
    expect(denied.status).toBe(403);
    const body = (await denied.json()) as { error: { code: string } };
    expect(body.error.code).toBe("invalid_access_jwt");

    const wrongAud = await signToken(primary, claimsAt({ aud: ["other"] }));
    const deniedAud = await fetchAs(
      "/mcp",
      initializeRequest({ "cf-access-jwt-assertion": wrongAud }),
      accessEnv,
    );
    expect(deniedAud.status).toBe(403);
  });

  it("refuses every path until both AUDs and the team domain are set", async () => {
    mockJwks([primary.jwk]);
    const deviceJwt = await signToken(primary, claimsAt({ aud: [DEVICE_AUD] }));
    const mcpJwt = await signToken(primary, claimsAt({ aud: [MCP_AUD] }));
    const envWithout = {
      DEVICE_AUTH: "access-jwt" as const,
      ACCESS_TEAM_DOMAIN: TEAM,
      ACCESS_AUD_DEVICE: undefined,
      ACCESS_AUD_MCP: undefined,
    };

    const cases: Array<[string, RequestInit, Partial<RelayEnv>]> = [
      ["/mcp", initializeRequest({ "cf-access-jwt-assertion": mcpJwt }), envWithout],
      [
        "/ws/device",
        deviceRequest({ "cf-access-jwt-assertion": deviceJwt }),
        envWithout,
      ],
      // Only one of the two applications configured is still incomplete.
      [
        "/mcp",
        initializeRequest({ "cf-access-jwt-assertion": mcpJwt }),
        { ...envWithout, ACCESS_AUD_MCP: MCP_AUD },
      ],
      [
        "/ws/device",
        deviceRequest({ "cf-access-jwt-assertion": deviceJwt }),
        { ...envWithout, ACCESS_AUD_DEVICE: DEVICE_AUD },
      ],
      // The team domain is required too.
      [
        "/mcp",
        initializeRequest({ "cf-access-jwt-assertion": mcpJwt }),
        { ...accessEnv, ACCESS_TEAM_DOMAIN: "" },
      ],
    ];

    for (const [path, init, overrides] of cases) {
      const response = await fetchAs(path, init, overrides);
      expect(response.status, `${path} ${JSON.stringify(overrides)}`).toBe(401);
      const body = (await response.json()) as { error: { code: string } };
      expect(body.error.code).toBe("device_auth_unconfigured");
    }
  });

  it("refuses stub credentials when DEVICE_AUTH is reject", async () => {
    const response = await fetchAs(
      "/mcp",
      initializeRequest({
        "cf-access-client-id": "test-client-id",
        "cf-access-client-secret": "test-client-secret",
      }),
      { DEVICE_AUTH: "reject" },
    );
    expect(response.status).toBe(401);
    const body = (await response.json()) as { error: { code: string } };
    expect(body.error.code).toBe("device_auth_unconfigured");
  });
});
