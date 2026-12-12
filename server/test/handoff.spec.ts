import { env, runDurableObjectAlarm, runInDurableObject } from "cloudflare:test";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { clearAccessJwksCache } from "../src/shared/auth/access-jwt.js";
import { connectDevice, fetchAs, sayHello } from "./helpers.js";

const algorithm = {
  name: "RSASSA-PKCS1-v1_5",
  modulusLength: 2048,
  publicExponent: new Uint8Array([1, 0, 1]),
  hash: "SHA-256",
};
const origin = "https://relay.test";
const team = "https://team.cloudflareaccess.com";
const recipient = "recipient-subject";
const originalFetch = globalThis.fetch;
let signingKey: CryptoKey;
let mcpJwt: string;
let readerJwt: string;
let wrongReaderJwt: string;

function base64url(bytes: Uint8Array): string {
  return btoa(Array.from(bytes, n => String.fromCharCode(n)).join("")).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function issue(aud: string | string[], sub: string, service?: string): Promise<string> {
  return signClaims({
    iss: team, aud, sub, ...(service ? { common_name: service } : { email: "same@example.test" }), exp: Math.floor(Date.now() / 1000) + 300,
  });
}

async function signClaims(claims: Record<string, unknown>): Promise<string> {
  const encode = (value: unknown) => base64url(new TextEncoder().encode(JSON.stringify(value)));
  const signingInput = `${encode({ alg: "RS256", kid: "handoff-test-key" })}.${encode(claims)}`;
  const signature = await crypto.subtle.sign(algorithm, signingKey, new TextEncoder().encode(signingInput));
  return `${signingInput}.${base64url(new Uint8Array(signature))}`;
}

beforeAll(async () => {
  const pair = await crypto.subtle.generateKey(algorithm, true, ["sign", "verify"]);
  if (!("privateKey" in pair)) throw new Error("Expected a key pair");
  signingKey = pair.privateKey;
  const jwk = await crypto.subtle.exportKey("jwk", pair.publicKey);
  clearAccessJwksCache();
  globalThis.fetch = async (input, init) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    if (url === team + "/cdn-cgi/access/certs") return Response.json({ keys: [{ ...jwk, kid: "handoff-test-key" }] });
    return originalFetch(input, init);
  };
  mcpJwt = await issue("test-aud-duet", recipient);
  readerJwt = await issue("test-aud-reader", recipient);
  wrongReaderJwt = await issue("test-aud-reader", "another-subject");
});

afterAll(() => {
  globalThis.fetch = originalFetch;
  clearAccessJwksCache();
});

function request(path: string, init: RequestInit = {}): Promise<Response> {
  return fetchAs(path, init, { DEVICE_AUTH: "access-jwt" });
}

function auth(jwt: string) {
  return { "cf-access-jwt-assertion": jwt };
}

async function rpc(method: string, params: Record<string, unknown>, jwt = mcpJwt, agent = "/duet/mcp"): Promise<Response> {
  return request(agent.startsWith("/") ? agent : `/mcp/${agent}`, {
    method: "POST",
    headers: { ...auth(jwt), "content-type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
  });
}

function call(name: string, args: Record<string, unknown>, jwt?: string, agent?: string) {
  return rpc("tools/call", { name, arguments: args }, jwt, agent);
}

interface Allocation {
  id: string;
  read_url: string;
  write_url: string;
}

async function allocate(jwt?: string, agent?: string): Promise<Allocation> {
  const response = await call("allocate_handoff", { expires_in_seconds: 600 }, jwt, agent);
  expect(response.status).toBe(200);
  const result = await response.json<{ result: { isError: boolean; structuredContent: Allocation } }>();
  expect(result.result.isError).toBe(false);
  return result.result.structuredContent;
}

const entries = [
  { key: "<script>あ</script>", type: "text", value: "<img src=x onerror=alert(1)>\u0000🙂" },
  { key: "../file?#", type: "binary", value: btoa(String.fromCharCode(0, 255, 128, 42)) },
  { key: "__proto__", type: "text", value: "" },
];
const sorted = [...entries].sort((a, b) => a.key < b.key ? -1 : 1);

function submit(allocation: Allocation, body: unknown = entries, capability?: string): Promise<Response> {
  const write = new URL(allocation.write_url);
  return request(write.pathname, {
    method: "POST",
    headers: { "content-type": "application/json", "x-handoff-write-token": capability ?? write.hash.slice(1) },
    body: JSON.stringify(body),
  });
}

function read(allocation: Allocation, jwt = readerJwt, page = false) {
  return request(new URL(allocation.read_url).pathname + (page ? "" : "/data"), { headers: auth(jwt) });
}

async function status(allocation: Allocation, agent?: string, jwt?: string) {
  const response = await call("get_handoff_status", { id: allocation.id, key: "../file?#", include: "values" }, jwt, agent);
  expect(response.status).toBe(200);
  return (await response.json<{ result: { structuredContent: unknown } }>()).result.structuredContent;
}

describe("handoff through the real remote MCP and human HTTP routes", () => {
  it("keeps public Handoff HTTP routes closed with storage bound and enablement unset", async () => {
    const response = await fetchAs("/handoff/assets/write.js", {}, { HANDOFF_ENABLED: undefined });
    expect(response.status).toBe(404);
    expect(response.headers.get("cache-control")).toBe("no-store");
  });

  it("binds the dedicated device credential to the two Handoff tools and denies WebSocket use", async () => {
    const credential = "example-handoff-service";
    const config = {
      DEVICE_AUTH: "access-jwt",
      HANDOFF_TOOLSMITH_CLIENT_ID: credential,
      HANDOFF_TOOLSMITH_AGENT: "fixture-toolsmith",
    };
    const handoffJwt = await issue("test-aud-device", "dedicated-subject", credential);
    const path = "/device/handoff/mcp";
    const call = (jwt: string, method: string, params = {}) => fetchAs(path, {
      method: "POST",
      headers: { ...auth(jwt), "content-type": "application/json", "x-relay-host": "fake-host" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
    }, config);
    const list = await call(handoffJwt, "tools/list");
    expect(list.status).toBe(200);
    const names = await list.json<{ result: { tools: { name: string }[] } }>();
    expect(names.result.tools.map(tool => tool.name)).toEqual(["allocate_handoff", "get_handoff_status"]);
    expect((await call(await issue("test-aud-device", "other-subject", "dummy-device"), "tools/list")).status).toBe(403);
    expect((await call(await issue(["test-aud-device", "test-aud-mcp"], "dedicated-subject", credential), "tools/list")).status).toBe(403);
    expect((await call(mcpJwt, "tools/list")).status).toBe(403);
    const ws = await fetchAs("/device/ws", {
      headers: { ...auth(handoffJwt), upgrade: "websocket" },
    }, { ...config, HANDOFF_ENABLED: undefined });
    expect(ws.status).toBe(403);
    const allocated = await call(handoffJwt, "tools/call", {
      name: "allocate_handoff", arguments: { expires_in_seconds: 600 },
    });
    const result = await allocated.json<{ result: { isError: boolean; structuredContent: Allocation } }>();
    expect(result.result.isError).toBe(false);
    const allocation = result.result.structuredContent;
    expect((await submit(allocation)).status).toBe(201);
    expect((await read(allocation)).status).toBe(200);
    const status = await call(handoffJwt, "tools/call", { name: "get_handoff_status", arguments: { id: allocation.id } });
    expect((await status.json<{ result: { structuredContent: unknown } }>()).result.structuredContent).toEqual({ state: "submitted" });
  });

  it("allows an anonymous submission and limits MCP to status", async () => {
    const list = await rpc("tools/list", {});
    expect(await list.text()).toContain("allocate_handoff");
    expect((await call("allocate_handoff", { expires_in_seconds: 60 }, readerJwt)).status).toBe(403);
    const legacyInput = await call("allocate_handoff", { recipient_subject: recipient, expires_in_seconds: 60 });
    expect(await legacyInput.json()).toMatchObject({ result: { isError: true, structuredContent: {
      error: { code: "invalid_handoff_allocation", status: 400 },
    } } });
    const allocation = await allocate();
    const write = new URL(allocation.write_url);
    expect(write.origin).toBe(origin);
    expect(write.hash.slice(1)).toMatch(/^[a-f0-9]{64}$/);
    expect(write.hash.slice(1)).not.toBe(allocation.id);
    const page = await request(write.pathname);
    expect(page.status).toBe(200);
    expect(page.headers.get("referrer-policy")).toBe("no-referrer");
    expect(page.headers.get("content-security-policy")).toContain("frame-ancestors 'none'");
    expect(await page.text()).not.toContain(write.hash.slice(1));
    expect((await request(write.pathname, { method: "HEAD" })).status).toBe(200);
    expect(await status(allocation)).toEqual({ state: "pending" });
    expect((await read(allocation)).status).toBe(404);
    expect((await submit(allocation, entries, allocation.id)).status).toBe(403);
    expect((await submit(allocation, [entries[0], { key: "invalid", type: "binary", value: "??!" }])).status).toBe(400);
    expect((await read(allocation)).status).toBe(404);
    expect((await submit(allocation, [{ key: "large", type: "text", value: "x".repeat(1024 * 1024) }])).status).toBe(413);
    expect((await submit(allocation)).status).toBe(201);
    expect(await status(allocation)).toEqual({ state: "submitted" });
    expect(await status(allocation, "/muse/mcp", await issue("test-aud-muse", recipient))).toMatchObject({ error: { status: 404 } });
    expect(await status(allocation, undefined, await issue("test-aud-duet", "other-subject"))).toMatchObject({ error: { status: 404 } });
    expect((await request(new URL(allocation.read_url).pathname + "/data")).status).toBe(401);
    expect((await read(allocation, await issue("test-aud-device", "device", "dummy-device"))).status).toBe(403);
    expect((await read(allocation, await issue("test-aud-reader", recipient, "dummy-device"))).status).toBe(403);
    expect((await read(allocation, mcpJwt)).status).toBe(403);
    expect((await read(allocation, await issue(["test-aud-reader", "test-aud-duet"], recipient))).status).toBe(403);
    expect((await read(allocation, readerJwt, true)).status).toBe(200);
    expect((await read(allocation, mcpJwt, true)).status).toBe(403);
    const received = await read(allocation);
    expect(received.headers.get("cache-control")).toBe("no-store");
    expect(await received.json()).toEqual(sorted);
    expect((await request("/handoff/assets/read.js")).status).toBe(200);
  });

  it("retires the identity lookup", async () => {
    const path = "/handoff/read/identity";
    const response = await request(path, { headers: auth(readerJwt) });
    expect(response.status).toBe(404);
  });

  it("keeps stored legacy restrictions and fails closed on a record without a reader policy", async () => {
    const allocation = await allocate();
    expect((await submit(allocation)).status).toBe(201);
    const namespace = env.HANDOFFS;
    if (!namespace) throw new Error("Missing local handoff namespace");
    const stub = namespace.get(namespace.idFromName(allocation.id));
    await runInDurableObject(stub, async (_instance, state) => {
      const metadata = await state.storage.get<Record<string, unknown>>("allocation");
      if (!metadata) throw new Error("Missing allocation");
      const { reader, ...legacy } = metadata;
      expect(reader).toBe("owner");
      await state.storage.put("allocation", { ...legacy, recipient });
    });
    expect((await read(allocation, wrongReaderJwt, true)).status).toBe(403);
    expect((await read(allocation, wrongReaderJwt)).status).toBe(403);
    expect(await (await read(allocation)).json()).toEqual(sorted);
    await runInDurableObject(stub, async (_instance, state) => {
      const legacy = await state.storage.get<Record<string, unknown>>("allocation");
      if (!legacy) throw new Error("Missing legacy allocation");
      delete legacy.recipient;
      await state.storage.put("allocation", legacy);
    });
    expect((await read(allocation)).status).toBe(403);
  });

  it.each(["muse", "duet", "dots"])("allocates through the dedicated %s entry", async (profile) => {
    const path = `/${profile}/mcp`;
    const jwt = await issue(`test-aud-${profile}`, recipient);
    expect((await rpc("tools/list", {}, await issue("test-aud-e2e", recipient), path)).status).toBe(403);
    const tools = await rpc("tools/list", {}, jwt, path);
    expect(tools.status).toBe(200);
    expect(await tools.json()).toMatchObject({ result: { tools: expect.arrayContaining([
      expect.objectContaining({ name: "list_agents" }),
      expect.objectContaining({ name: "allocate_handoff" }),
      expect.objectContaining({ name: "get_handoff_status" }),
    ]) } });
    const allocation = await allocate(jwt, path);
    expect(await status(allocation, path, jwt)).toEqual({ state: "pending" });
    expect((await submit(allocation)).status).toBe(201);
    expect(await status(allocation, path, jwt)).toEqual({ state: "submitted" });
    expect(await (await read(allocation)).json()).toEqual(sorted);
    expect((await read(allocation, jwt)).status).toBe(403);
    expect((await rpc("tools/list", {}, mcpJwt, "/mcp/muse")).status).toBe(404);
    if (profile !== "muse") {
      expect(await status(allocation, "/muse/mcp", await issue("test-aud-muse", recipient)))
        .toMatchObject({ error: { status: 404 } });
    }
  });

  it("grants the authenticated daemon and declared ToolSmith only allocation and status", async () => {
    const owner = await connectDevice();
    const other = await connectDevice({ host: "other" });
    try {
      const bot = { agent_id: "fixture-toolsmith", name: "ToolSmith" };
      const plain = { agent_id: "other-bot", name: "Other" };
      await sayHello(owner, [plain]);
      await sayHello(other, [bot]);
      const args = { expires_in_seconds: 600 };
      expect(await owner.call(bot.agent_id, "allocate_handoff", args)).toMatchObject({ ok: false, error: { status: 403 } });
      expect(await owner.call(plain.agent_id, "allocate_handoff", args)).toMatchObject({ ok: false, error: { status: 403 } });
      expect(await other.call(bot.agent_id, "allocate_handoff", args)).toMatchObject({ ok: false, error: { status: 403 } });
      owner.send({ type: "agents_snapshot", agents: [bot, plain], skipped_agents: 0, observed_at: new Date().toISOString() });
      const frame = await owner.call(bot.agent_id, "allocate_handoff", args);
      expect(frame.ok).toBe(true);
      const allocation = frame.result as Allocation;
      const query = { id: allocation.id, include: "values" };
      expect(await owner.call(bot.agent_id, "get_handoff_status", query)).toMatchObject({ ok: true, result: { state: "pending" } });
      expect((await submit(allocation)).status).toBe(201);
      expect((await owner.call(bot.agent_id, "get_handoff_status", query)).result).toEqual({ state: "submitted" });
      expect(await status(allocation)).toMatchObject({ error: { status: 404 } });
      expect(await (await read(allocation)).json()).toEqual(sorted);
    } finally {
      owner.close();
      other.close();
    }
  });

  it("publishes a single batch under races and supports whole-batch retries", async () => {
    const allocation = await allocate();
    const different = [{ key: "other", type: "text", value: "other dummy value" }];
    const attempts = await Promise.all([submit(allocation), submit(allocation, different)]);
    expect(attempts.map(x => x.status).sort()).toEqual([201, 409]);
    const winner = attempts[0]?.status === 201 ? sorted : different;
    expect(await (await read(allocation)).json()).toEqual(winner);
    expect((await submit(allocation, [...winner].reverse())).status).toBe(200);
    const same = await allocate();
    expect((await Promise.all([submit(same), submit(same, [...entries].reverse())])).map(x => x.status).sort()).toEqual([200, 201]);
  });

  it("enforces logical expiry and sweeps a late object on its next alarm", async () => {
    const allocation = await allocate();
    expect((await submit(allocation)).status).toBe(201);
    const namespace = env.HANDOFFS;
    const bucket = env.HANDOFF_BUCKET;
    if (!namespace || !bucket) throw new Error("Missing local handoff bindings");
    const id = namespace.idFromName(allocation.id);
    const stub = namespace.get(id);
    await runInDurableObject(stub, async (_instance, state) => {
      const metadata = await state.storage.get<Record<string, unknown>>("allocation");
      await state.storage.put("allocation", { ...metadata, expiresAt: Date.now() - 100 });
    });
    expect(await status(allocation)).toEqual({ state: "expired" });
    expect((await read(allocation)).status).toBe(410);
    expect((await submit(allocation)).status).toBe(410);
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    expect(await bucket.head(id.toString())).toBeNull();
    await bucket.put(id.toString(), "dummy late object");
    expect((await read(allocation)).status).toBe(404);
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    expect(await bucket.head(id.toString())).toBeNull();
  });

  it("recovers from storage failures without exposing a partial submission", async () => {
    const allocation = await allocate();
    const namespace = env.HANDOFFS;
    const bucket = env.HANDOFF_BUCKET;
    if (!namespace || !bucket) throw new Error("Missing local handoff bindings");
    const id = namespace.idFromName(allocation.id);
    const stub = namespace.get(id);
    await runInDurableObject(stub, async (instance) => {
      // Inject the provider failure in the implementation's DO instance. Run the
      // real method with the injected binding and restore it before HTTP reads.
      const bucketInObject = Reflect.get(instance, "env").HANDOFF_BUCKET as R2Bucket;
      const put = bucketInObject.put;
      bucketInObject.put = async () => { throw new Error("injected put failure"); };
      try {
        const url = new URL(allocation.write_url);
        const response = await instance.fetch(new Request("https://handoff.internal/submit", {
          method: "POST",
          headers: { "content-type": "application/json", "x-handoff-write-token": url.hash.slice(1) },
          body: JSON.stringify(entries),
        }));
        expect(response.status).toBe(503);
      } finally {
        bucketInObject.put = put;
      }
    });
    expect(await status(allocation)).toEqual({ state: "pending" });
    expect((await read(allocation)).status).toBe(404);
    expect((await submit(allocation)).status).toBe(201);
    await runInDurableObject(stub, async (instance, state) => {
      const metadata = await state.storage.get<Record<string, unknown>>("allocation");
      await state.storage.put("allocation", { ...metadata, expiresAt: Date.now() - 100 });
      const bucketInObject = Reflect.get(instance, "env").HANDOFF_BUCKET as R2Bucket;
      const remove = bucketInObject.delete;
      bucketInObject.delete = async () => { throw new Error("injected delete failure"); };
      try {
        if (!instance.alarm) throw new Error("Missing handoff alarm");
        await instance.alarm();
        const retry = await state.storage.getAlarm();
        expect(retry).toBeGreaterThan(Date.now());
      } finally {
        bucketInObject.delete = remove;
      }
    });
    expect(await bucket.head(id.toString())).not.toBeNull();
    expect((await read(allocation)).status).toBe(410);
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    expect(await bucket.head(id.toString())).toBeNull();
  });

  it("recognizes a retry when R2 committed before reporting an error", async () => {
    const allocation = await allocate();
    const namespace = env.HANDOFFS;
    if (!namespace) throw new Error("Missing local handoff binding");
    const stub = namespace.get(namespace.idFromName(allocation.id));
    await runInDurableObject(stub, async (instance) => {
      const bucket = Reflect.get(instance, "env").HANDOFF_BUCKET as R2Bucket;
      const put = bucket.put;
      bucket.put = async (...args: Parameters<R2Bucket["put"]>) => {
        await put.call(bucket, ...args);
        throw new Error("injected result loss");
      };
      try {
        const url = new URL(allocation.write_url);
        const response = await instance.fetch(new Request("https://handoff.internal/submit", {
          method: "POST",
          headers: { "content-type": "application/json", "x-handoff-write-token": url.hash.slice(1) },
          body: JSON.stringify(entries),
        }));
        expect(response.status).toBe(503);
      } finally {
        bucket.put = put;
      }
    });
    expect(await status(allocation)).toEqual({ state: "submitted" });
    expect((await submit(allocation)).status).toBe(200);
    expect(await (await read(allocation)).json()).toEqual(sorted);
  });
});
