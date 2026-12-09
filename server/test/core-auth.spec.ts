import { describe, expect, it } from "vitest";

import {
  accessConfigFromEnv,
  authenticateDevice,
  authInputFromEnv,
  constantTimeEqual,
  deviceIdFor,
  normaliseHostName,
  normaliseMode,
  readDeviceCredentials,
  readHeader,
} from "../src/core/auth.js";

const headers = (init: Record<string, string>) => new Headers(init);

const stubConfig = {
  stubClientId: "client-1",
  stubClientSecret: "secret-1",
};

describe("device auth mode", () => {
  it("defaults to reject for anything unrecognised", () => {
    expect(normaliseMode(undefined)).toBe("reject");
    expect(normaliseMode("")).toBe("reject");
    expect(normaliseMode("none")).toBe("reject");
    expect(normaliseMode("ACCESS-JWT")).toBe("reject");
    expect(normaliseMode("stub")).toBe("stub");
    expect(normaliseMode("access-jwt")).toBe("access-jwt");
  });

  it("refuses every request in reject mode, even with credentials", async () => {
    const decision = await authenticateDevice({
      headers: headers({
        "cf-access-client-id": "client-1",
        "cf-access-client-secret": "secret-1",
      }),
      mode: undefined,
      config: stubConfig,
    });
    expect(decision.ok).toBe(false);
    if (!decision.ok) {
      expect(decision.status).toBe(401);
      expect(decision.code).toBe("device_auth_unconfigured");
    }
  });

  it("refuses when the stub secret is not configured", async () => {
    const decision = await authenticateDevice({
      headers: headers({
        "cf-access-client-id": "client-1",
        "cf-access-client-secret": "secret-1",
      }),
      mode: "stub",
      config: {},
    });
    expect(decision.ok).toBe(false);
    if (!decision.ok) expect(decision.code).toBe("device_auth_unconfigured");
  });
});

describe("stub mode", () => {
  it("accepts the configured client id and secret", async () => {
    const decision = await authenticateDevice({
      headers: headers({
        "cf-access-client-id": "client-1",
        "cf-access-client-secret": "secret-1",
      }),
      mode: "stub",
      config: stubConfig,
    });
    expect(decision.ok).toBe(true);
    if (decision.ok) {
      expect(decision.identity).toEqual({
        deviceId: "stub:client-1",
        clientId: "client-1",
        via: "stub",
      });
    }
  });

  it("refuses missing and wrong credentials", async () => {
    const missing = await authenticateDevice({
      headers: new Headers(),
      mode: "stub",
      config: stubConfig,
    });
    expect(missing.ok).toBe(false);
    if (!missing.ok) {
      expect(missing.status).toBe(401);
      expect(missing.code).toBe("missing_device_credentials");
    }

    for (const bad of [
      { "cf-access-client-id": "client-1", "cf-access-client-secret": "wrong" },
      { "cf-access-client-id": "wrong", "cf-access-client-secret": "secret-1" },
    ]) {
      const decision = await authenticateDevice({
        headers: headers(bad),
        mode: "stub",
        config: stubConfig,
      });
      expect(decision.ok).toBe(false);
      if (!decision.ok) {
        expect(decision.status).toBe(403);
        expect(decision.code).toBe("invalid_device_credentials");
      }
    }

    const noSecret = await authenticateDevice({
      headers: headers({ "cf-access-client-id": "client-1" }),
      mode: "stub",
      config: stubConfig,
    });
    expect(noSecret.ok).toBe(false);
    if (!noSecret.ok) {
      expect(noSecret.status).toBe(401);
      expect(noSecret.code).toBe("missing_device_credentials");
    }
  });
});

describe("access-jwt mode", () => {
  it("refuses when no verifier is wired", async () => {
    const decision = await authenticateDevice({
      headers: headers({ "cf-access-jwt-assertion": "abc.def.ghi" }),
      mode: "access-jwt",
    });
    expect(decision.ok).toBe(false);
    if (!decision.ok) {
      expect(decision.status).toBe(401);
      expect(decision.code).toBe("device_auth_unconfigured");
    }
  });

  it("refuses without a JWT header", async () => {
    const decision = await authenticateDevice({
      headers: new Headers(),
      mode: "access-jwt",
      verifyAccessJwt: async () => ({ clientId: "unused", via: "access-jwt" }),
    });
    expect(decision.ok).toBe(false);
    if (!decision.ok) {
      expect(decision.status).toBe(401);
      expect(decision.code).toBe("missing_access_jwt");
    }
  });

  it("accepts a verified identity and derives the device id from it", async () => {
    const decision = await authenticateDevice({
      headers: headers({ "cf-access-jwt-assertion": "abc.def.ghi" }),
      mode: "access-jwt",
      verifyAccessJwt: async (jwt) => {
        expect(jwt).toBe("abc.def.ghi");
        return { clientId: "service-token-1", via: "access-jwt" };
      },
    });
    expect(decision.ok).toBe(true);
    if (decision.ok) {
      expect(decision.identity).toEqual({
        deviceId: "access:service-token-1",
        clientId: "service-token-1",
        via: "access-jwt",
      });
    }
  });

  it("refuses when the verifier throws or returns no identity", async () => {
    const throwing = await authenticateDevice({
      headers: headers({ "cf-access-jwt-assertion": "abc.def.ghi" }),
      mode: "access-jwt",
      verifyAccessJwt: async () => {
        throw new Error("signature does not verify");
      },
    });
    expect(throwing.ok).toBe(false);
    if (!throwing.ok) {
      expect(throwing.status).toBe(403);
      expect(throwing.code).toBe("invalid_access_jwt");
      expect(throwing.message).toContain("signature");
    }

    const empty = await authenticateDevice({
      headers: headers({ "cf-access-jwt-assertion": "abc.def.ghi" }),
      mode: "access-jwt",
      verifyAccessJwt: async () => ({ clientId: "", via: "access-jwt" }),
    });
    expect(empty.ok).toBe(false);
    if (!empty.ok) expect(empty.status).toBe(403);
  });
});

describe("header helpers", () => {
  it("reads headers from Headers and from plain objects, case-insensitively", () => {
    expect(readHeader(headers({ "Cf-Access-Client-Id": "a" }), "cf-access-client-id")).toBe("a");
    expect(readHeader({ "CF-ACCESS-CLIENT-ID": "b" }, "cf-access-client-id")).toBe("b");
    expect(readHeader(undefined, "x")).toBe("");
    expect(readDeviceCredentials(undefined)).toEqual({ clientId: "", clientSecret: "", jwt: "" });
  });

  it("trims credentials and keeps them apart", () => {
    expect(
      readDeviceCredentials(
        headers({
          "cf-access-client-id": " id ",
          "cf-access-client-secret": " secret ",
          "cf-access-jwt-assertion": " jwt ",
        }),
      ),
    ).toEqual({ clientId: "id", clientSecret: "secret", jwt: "jwt" });
  });

  it("compares secrets without leaking length through an early return", () => {
    expect(constantTimeEqual("abc", "abc")).toBe(true);
    expect(constantTimeEqual("abc", "abd")).toBe(false);
    expect(constantTimeEqual("abc", "abcd")).toBe(false);
    expect(constantTimeEqual("", "")).toBe(true);
    expect(constantTimeEqual("", "a")).toBe(false);
  });

  it("maps env to auth inputs", () => {
    expect(
      authInputFromEnv({
        DEVICE_AUTH: "access-jwt",
        ACCESS_TEAM_DOMAIN: "team.cloudflareaccess.com",
        ACCESS_AUD_DEVICE: "aud-device",
        ACCESS_AUD_MCP: "aud-mcp",
      } as RelayEnv),
    ).toEqual({
      mode: "access-jwt",
      config: {
        stubClientId: undefined,
        stubClientSecret: undefined,
      },
    });
  });

  it("needs both application AUDs before Access verification is usable", () => {
    const base = {
      ACCESS_TEAM_DOMAIN: "team.cloudflareaccess.com",
      ACCESS_AUD_DEVICE: "aud-device",
      ACCESS_AUD_MCP: "aud-mcp",
    };
    expect(accessConfigFromEnv(base)).toEqual({
      teamDomain: "team.cloudflareaccess.com",
      device: "aud-device",
      mcp: "aud-mcp",
    });
    // Trims, and refuses a half-configured deployment either way round.
    expect(accessConfigFromEnv({ ...base, ACCESS_AUD_MCP: "  " })).toBeUndefined();
    expect(accessConfigFromEnv({ ...base, ACCESS_AUD_DEVICE: "" })).toBeUndefined();
    expect(accessConfigFromEnv({ ...base, ACCESS_TEAM_DOMAIN: undefined })).toBeUndefined();
    expect(
      accessConfigFromEnv({ ...base, ACCESS_TEAM_DOMAIN: " team.cloudflareaccess.com " }),
    ).toEqual({ teamDomain: "team.cloudflareaccess.com", device: "aud-device", mcp: "aud-mcp" });
  });
});

describe("host name in the device id", () => {
  const stubHeaders = headers({ "cf-access-client-id": "client-1", "cf-access-client-secret": "secret-1" });

  it("lower-cases and accepts DNS-style names", () => {
    expect(normaliseHostName(" DESKTOP-PJNFA6R ")).toEqual({ ok: true, value: "<host-label>" });
    expect(normaliseHostName("pc.local")).toEqual({ ok: true, value: "pc.local" });
  });

  it("refuses names that could blur the id, and empty or oversized ones", () => {
    for (const bad of ["a:b", "a b", "-lead", "trail-", "a/b", "x".repeat(64), "ü"]) {
      expect(normaliseHostName(bad).ok, bad).toBe(false);
    }
  });

  it("keeps the old id when no host is sent (an old daemon)", () => {
    expect(deviceIdFor("stub", "client-1")).toBe("stub:client-1");
    expect(deviceIdFor("access", "client-1")).toBe("access:client-1");
  });

  it("folds a host into the id in stub mode", async () => {
    const decision = await authenticateDevice({
      headers: stubHeaders,
      host: "Desktop-PJNFA6R",
      mode: "stub",
      config: stubConfig,
    });
    expect(decision).toMatchObject({ ok: true, identity: { deviceId: "stub:client-1:<host-label>" } });
  });

  it("folds a host into the id for a verified Access identity", async () => {
    const decision = await authenticateDevice({
      headers: headers({ "cf-access-jwt-assertion": "jwt" }),
      host: "linux-host",
      mode: "access-jwt",
      verifyAccessJwt: async () => ({ clientId: "svc.access", via: "access-jwt" }),
    });
    expect(decision).toMatchObject({ ok: true, identity: { deviceId: "access:svc.access:linux-host" } });
  });

  it("keeps the old id for an empty host header", async () => {
    const decision = await authenticateDevice({
      headers: stubHeaders,
      host: "   ",
      mode: "stub",
      config: stubConfig,
    });
    expect(decision).toMatchObject({ ok: true, identity: { deviceId: "stub:client-1" } });
  });

  it("refuses a malformed host before any credential is checked", async () => {
    const decision = await authenticateDevice({
      headers: stubHeaders,
      host: "bad:host",
      mode: "stub",
      config: stubConfig,
    });
    expect(decision).toMatchObject({ ok: false, status: 400, code: "invalid_device_host" });
  });
});
