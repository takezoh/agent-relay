// Agent Auth for scripts/relay-decide-e2e.mjs, on 127.0.0.1, from a checkout
// of the agent-auth repository: its own approval rules run unchanged
// (src/approval/api.ts, object.ts, service.ts, state.ts, page.ts). Two things
// are replaced, because they need Cloudflare: Access, by an exact match on the
// relay Service Token's client id, and the Durable Object runtime, by one
// in-memory object per request id. A /_test route decides as the approver
// through the real view and decide code (the page's csrf), and moves this
// process's clock to reach an expiry. It never reaches a real Agent Auth.
//
// node scripts/e2e/agent-auth-local.mjs --agent-auth <checkout> --port <n> --client-id <id> --approver <subject>
import { createServer } from "node:http";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { pathToFileURL, fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

const { values: options } = parseArgs({
  options: { "agent-auth": { type: "string" }, port: { type: "string" }, "client-id": { type: "string" }, approver: { type: "string" } },
});
for (const name of ["agent-auth", "port", "client-id", "approver"]) {
  if (!options[name]) throw new Error(`--${name} is required`);
}
const checkout = resolve(options["agent-auth"]).replaceAll("\\", "/");
const root = fileURLToPath(new URL("../../", import.meta.url));
const { build } = await import(pathToFileURL(join(root, "server", "node_modules", "esbuild", "lib", "main.js")).href);

// The clock offset reaches every Date.now() the approval rules read. While
// `held`, result reads wait, so a test can move the clock between a decision
// and the daemon's next read.
let offset = 0;
let held = null;
const realNow = Date.now.bind(Date);
Date.now = () => realNow() + offset;

const work = mkdtempSync(join(tmpdir(), "agent-auth-local-"));
writeFileSync(join(work, "entry.ts"), `
export { completeRequest, createRequest, readResult } from "${checkout}/src/approval/api.ts";
export { DeviceApproval } from "${checkout}/src/approval/object.ts";
`);
await build({ entryPoints: [join(work, "entry.ts")], bundle: true, platform: "node", format: "esm", outfile: join(work, "entry.mjs"), logLevel: "error" });
const { completeRequest, createRequest, readResult, DeviceApproval } = await import(pathToFileURL(join(work, "entry.mjs")).href);
rmSync(work, { recursive: true, force: true });

class MemoryStorage {
  map = new Map();
  kv = { get: (key) => structuredClone(this.map.get(key)), put: (key, value) => void this.map.set(key, structuredClone(value)) };
  transactionSync(run) {
    return run();
  }
  async setAlarm() {}
  async deleteAll() {
    this.map.clear();
  }
}
const objects = new Map();
const namespace = {
  idFromName: (name) => name,
  get(id) {
    if (!objects.has(id)) objects.set(id, { storage: new MemoryStorage() });
    const entry = objects.get(id);
    entry.object ??= new DeviceApproval({ storage: entry.storage });
    return { fetch: (url, init) => entry.object.fetch(new Request(url, init)) };
  },
};

const clientId = options["client-id"];
const approver = options.approver;
const rule = { clientId, name: "relay-decide-e2e", maxTtlSeconds: 900 };
const origin = `http://127.0.0.1:${options.port}`;
const ID = /^\d{13}-[a-f0-9]{32}$/;

async function readBody(request) {
  const chunks = [];
  for await (const chunk of request) chunks.push(chunk);
  return Buffer.concat(chunks).toString("utf8");
}

function send(response, status, body, type = "application/json") {
  response.writeHead(status, body === undefined ? {} : { "content-type": type });
  response.end(body === undefined ? undefined : typeof body === "string" ? body : JSON.stringify(body));
}

/** As the approver: open the real approval page, take its csrf, and post the decision. */
async function decide(id, decision) {
  const stub = namespace.get(id);
  const page = await stub.fetch(`https://approval.internal/view/${id}`, { headers: { "x-approval-human": approver } });
  if (page.status !== 200) return page.status;
  const csrf = /name="csrf" value="([^"]+)"/.exec(await page.text())?.[1] ?? "";
  const decided = await stub.fetch(`https://approval.internal/decide/${id}`, {
    method: "POST",
    headers: { "x-approval-human": approver },
    body: new URLSearchParams({ csrf, decision }).toString(),
    redirect: "manual",
  });
  return decided.status;
}

const server = createServer(async (request, response) => {
  try {
    const url = new URL(request.url, origin);
    const test = /^\/_test\/(decide|clock|records|hold|release)(?:\/([^/]+))?$/.exec(url.pathname);
    if (test) {
      if (test[1] === "hold") {
        let release;
        held = { promise: new Promise((resolve) => (release = resolve)), release };
        return send(response, 200, { held: true });
      }
      if (test[1] === "release") {
        held?.release();
        held = null;
        return send(response, 200, { held: false });
      }
      if (test[1] === "decide") return send(response, 200, { status: await decide(test[2], JSON.parse(await readBody(request)).decision) });
      if (test[1] === "clock") {
        offset = Number(JSON.parse(await readBody(request)).offsetMs) || 0;
        return send(response, 200, { offsetMs: offset });
      }
      const records = [...objects].map(([id, entry]) => ({ id, ...(entry.storage.map.get("request") ?? {}) }));
      return send(response, 200, records.map(({ id, decision, result, operation }) => ({ id, decision, result, expiresAt: operation?.expiresAt })));
    }
    // Access stand-in: the relay Service Token's client id, exactly.
    if (request.headers["cf-access-client-id"] !== clientId) return send(response, 403);
    const machine = /^\/device\/approvals\/([^/]+)(\/result)?$/.exec(url.pathname);
    if (!machine || !ID.test(machine[1])) return send(response, 404);
    const [, id, result] = machine;
    const type = String(request.headers["content-type"] ?? "").split(";")[0].trim().toLowerCase();
    if (result && request.method === "GET") {
      if (held) await held.promise;
      const outcome = await readResult(namespace, clientId, id);
      return outcome.body === undefined ? send(response, outcome.status) : send(response, 200, outcome.body);
    }
    if (result && request.method === "PUT") {
      if (type !== "text/plain") return send(response, 415);
      return send(response, await completeRequest(namespace, clientId, id, await readBody(request)));
    }
    if (!result && request.method === "PUT") {
      if (type !== "application/json") return send(response, 415);
      const outcome = await createRequest(namespace, rule, id, JSON.parse(await readBody(request)));
      return outcome.ok
        ? send(response, outcome.status, { approvalUrl: `${origin}/approval/${id}` })
        : send(response, outcome.status, { ok: false, error: { code: "approval_rejected", message: outcome.message } });
    }
    return send(response, 405);
  } catch (error) {
    send(response, 503, { error: String(error?.message ?? error) });
  }
});
server.listen(Number(options.port), "127.0.0.1", () => process.stdout.write(`agent-auth-local: listening on ${origin}\n`));
