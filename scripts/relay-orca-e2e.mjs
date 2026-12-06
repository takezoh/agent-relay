import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { cpSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

const root = fileURLToPath(new URL("../", import.meta.url));
const server = join(root, "server");
const wrangler = join(server, "node_modules", "wrangler", "bin", "wrangler.js");
const windows = process.platform === "win32";
const testBotName = "Agent Relay E2E";
const { values: options } = parseArgs({
  options: { orca: { type: "string", default: "orca" }, "test-bot": { type: "string" }, sender: { type: "string" } },
});
const target = options["test-bot"]?.toLowerCase();
assert.ok((target === undefined) === (options.sender === undefined), "Pass --test-bot and --sender together.");
if (target !== undefined) {
  assert.match(target, /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/, "--test-bot must be a UUID");
  assert.match(options.sender, /^term_[A-Za-z0-9_-]+$/, "--sender must be a test terminal handle");
}
assert.ok(existsSync(wrangler), "Install Wrangler with npm --prefix server ci.");

const env = Object.fromEntries(Object.entries(process.env).filter(([name]) =>
  !/^(AGENT_RELAY_|CLOUDFLARE_|WRANGLER_|ORCA_BIN$)/i.test(name)));
const children = [];
const interrupted = new AbortController();
for (const signal of ["SIGINT", "SIGTERM"]) {
  process.once(signal, () => interrupted.abort(new Error(signal)));
}

function start(label, command, args, settings = {}) {
  const child = spawn(command, args, {
    cwd: root, env, stdio: ["ignore", "pipe", "pipe"], detached: !windows, ...settings,
  });
  const entry = { child, label, output: "", stopped: null };
  children.push(entry);
  child.on("error", (error) => { entry.stopped = error.message; });
  child.on("exit", (code, signal) => { entry.stopped = signal ?? code; });
  for (const stream of [child.stdout, child.stderr]) {
    stream.setEncoding("utf8");
    stream.on("data", (chunk) => { entry.output = (entry.output + chunk).slice(-10_000); });
  }
  return entry;
}

function stop({ child }) {
  if (!child.pid) return;
  try {
    if (windows) execFileSync("taskkill.exe", ["/pid", String(child.pid), "/T", "/F"], { stdio: "ignore", timeout: 5000 });
    else process.kill(-child.pid, "SIGKILL");
  } catch (error) {
    if (!windows && error.code !== "ESRCH") throw error;
  }
}

async function waitFor(label, probe, timeout = 30_000) {
  const deadline = Date.now() + timeout;
  do {
    interrupted.signal.throwIfAborted();
    for (const entry of children) {
      assert.equal(entry.stopped, null, `${entry.label} exited: ${entry.stopped}`);
    }
    const value = await probe();
    if (value) return value;
    await delay(250, undefined, { signal: interrupted.signal });
  } while (Date.now() < deadline);
  throw new Error(`Timed out waiting for ${label}`);
}

// Keep the reservations open together so the three listeners get distinct ports.
async function reservePort() {
  const listener = createServer();
  await new Promise((resolve, reject) => {
    listener.once("error", reject);
    listener.listen(0, "127.0.0.1", resolve);
  });
  return listener;
}

const state = mkdtempSync(join(tmpdir(), "relay-orca-e2e-"));
const runID = randomUUID();
const secret = randomUUID();
const headers = {
  "CF-Access-Client-Id": runID,
  "CF-Access-Client-Secret": secret,
  "Content-Type": "application/json",
  Accept: "application/json, text/event-stream",
};
let rpcID = 0;

async function call(url, method, params = {}) {
  const id = ++rpcID;
  const response = await fetch(url, {
    method: "POST", headers, redirect: "error", signal: AbortSignal.timeout(8000),
    body: JSON.stringify({ jsonrpc: "2.0", id, method, params }),
  });
  assert.ok(response.ok, `${method}: HTTP ${response.status}`);
  const rpc = await response.json();
  assert.equal(rpc.id, id);
  assert.equal(rpc.error, undefined, JSON.stringify(rpc.error));
  return rpc.result;
}

async function tool(url, name, args = {}, expectedError) {
  const result = await call(url, "tools/call", { name, arguments: args });
  if (expectedError) {
    assert.equal(result.isError, true, name);
    assert.equal(result.structuredContent.error.code, expectedError, name);
  } else {
    assert.equal(result.isError, false, `${name}: ${result.content[0]?.text}`);
  }
  return result.structuredContent;
}

async function healthy(url, headers) {
  try {
    return (await fetch(url, { headers, signal: AbortSignal.timeout(1000), redirect: "error" })).ok;
  } catch {
    return false;
  }
}

try {
  const daemon = join(state, windows ? "relayd.exe" : "relayd");
  execFileSync("go", ["build", "-o", daemon, "./daemon/cmd/relayd"], { cwd: root, stdio: "inherit", timeout: 120_000 });
  const listeners = await Promise.all([reservePort(), reservePort(), reservePort()]);
  const [workerPort, inspectorPort, mcpPort] = listeners.map((listener) => listener.address().port);
  await Promise.all(listeners.map((listener) => new Promise((resolve) => listener.close(resolve))));

  const worker = join(state, "worker");
  cpSync(join(server, "src"), join(worker, "src"), { recursive: true });
  cpSync(join(server, "wrangler.toml"), join(worker, "wrangler.toml"));
  const emptyEnv = join(state, "empty.env");
  writeFileSync(emptyEnv, "# isolated local E2E\n");
  const remote = `http://127.0.0.1:${workerPort}`;
  const local = `http://127.0.0.1:${mcpPort}`;
  const mcp = remote + "/mcp";
  start("Wrangler", process.execPath, [wrangler, "dev", "--local", "--ip", "127.0.0.1",
    "--port", String(workerPort), "--inspector-ip", "127.0.0.1", "--inspector-port", String(inspectorPort),
    "--persist-to", join(state, "worker-data"), "--env-file", emptyEnv,
    "--infer-origin-from-routes=false", "--show-interactive-dev-session=false",
    "--var", "DEVICE_AUTH:stub", "--var", `DEVICE_AUTH_STUB_CLIENT_ID:${runID}`,
    "--var", `DEVICE_AUTH_STUB_CLIENT_SECRET:${secret}`], {
    cwd: worker, env: { ...env, CLOUDFLARE_LOAD_DEV_VARS_FROM_DOT_ENV: "false", WRANGLER_SEND_METRICS: "false" },
  });
  await waitFor("local Worker health", () => healthy(remote + "/healthz"));

  const mailbox = target
    ? ["--orca-from", options.sender, "--orca-mailbox", options.sender, "--sanitize-orca-env", "--reply-poll", "2s"]
    : [];
  start("relayd", daemon, ["run", "--url", remote.replace("http:", "ws:") + "/ws/device",
    "--state-dir", join(state, "daemon"), "--mcp-addr", `127.0.0.1:${mcpPort}`,
    "--orca", options.orca, "--device-name", "relay-orca-e2e", "--register-tools=false", ...mailbox], {
    env: { ...env, AGENT_RELAY_CLIENT_ID: runID, AGENT_RELAY_CLIENT_SECRET: secret },
  });
  const tokenFile = join(state, "daemon", "mcp-token");
  await waitFor("daemon local MCP health", async () => {
    let token;
    try {
      ({ token } = JSON.parse(readFileSync(tokenFile, "utf8")));
    } catch (error) {
      if (error.code === "ENOENT" || error instanceof SyntaxError) return false;
      throw error;
    }
    return healthy(local + "/healthz", { Authorization: `Bearer ${token}` });
  });
  const initialized = await call(mcp, "initialize", { protocolVersion: "2025-06-18",
    capabilities: {}, clientInfo: { name: "relay-orca-e2e", version: "1" } });
  assert.equal(initialized.serverInfo.name, "agent-relay");
  const bots = await waitFor("real Orca bot list via daemon WebSocket and Remote MCP", async () => {
    const snapshot = await tool(mcp, "list_bots");
    return snapshot.devices.some((device) => device.connected) && snapshot.bots.length ? snapshot.bots : null;
  });
  await tool(mcp, "send_message", { bot_id: randomUUID(), body: "Unknown E2E destination" }, "unknown_bot");
  assert.deepEqual((await tool(mcp, "list_messages", { direction: "sent" })).messages, []);
  console.log(`PASS: real Wrangler/workerd, Remote MCP, daemon, WebSocket, Orca CLI inventory (${bots.length} bots), and unknown-recipient refusal.`);

  if (target === undefined) {
    console.log("STOPPED BEFORE DELIVERY: no dedicated test Bot and test sender were supplied.");
  } else {
    const matching = bots.filter((bot) => bot.name === testBotName);
    assert.equal(matching.length, 1, `Expected exactly one Bot named "${testBotName}".`);
    assert.equal(matching[0].bot_id.toLowerCase(), target, "The test Bot name and UUID must both match.");
    const marker = `relay-e2e-${runID}`;
    const args = {
      bot_id: target,
      subject: "Agent Relay E2E",
      body: `This is a loopback test. Reply using your normal Orca chat answer with exactly this text: ${marker}. Do not call tools.`,
      idempotency_key: runID,
    };
    const first = await tool(mcp, "send_message", args);
    const second = await tool(mcp, "send_message", args);
    const id = first.message.message_id;
    assert.equal(first.idempotent_replay, false);
    assert.equal(second.idempotent_replay, true);
    assert.equal(second.message.message_id, id);
    await tool(mcp, "send_message", { ...args, body: marker }, "idempotency_conflict");

    const status = await waitFor("Orca receipt and correlated reply", async () => {
      const current = await tool(mcp, "get_message_status", { message_id: id });
      assert.ok(!["failed", "unknown", "expired"].includes(current.state), JSON.stringify(current));
      return current.has_reply ? current : null;
    }, 180_000);
    assert.ok(status.acks.daemon_at && status.acks.orca_at && status.orca_message_id, JSON.stringify(status));
    assert.equal(status.attempts, 1);
    // The mailbox is peeked, so the daemon encounters the same answer again.
    await delay(5000, undefined, { signal: interrupted.signal });
    const sent = await tool(mcp, "list_messages", { direction: "sent" });
    const inbox = await tool(mcp, "list_messages", { direction: "received", conversation: id });
    assert.equal(sent.messages.length, 1);
    assert.equal(inbox.messages.length, 1);
    assert.equal(inbox.messages[0].reply_to, id);
    assert.equal(inbox.messages[0].body.trim(), marker);
    const outbox = JSON.parse(readFileSync(join(state, "daemon", "outbox.json"), "utf8"));
    const record = outbox.records.find((entry) => entry.message_id === id);
    assert.equal(record.attempts, 1);
    assert.equal(record.orca_message_id, status.orca_message_id);
    assert.deepEqual(record.replies.map((reply) => reply.via), ["mailbox"]);
    console.log(`PASS: one delivery and one mailbox reply for ${id}, including replay and conflict checks.`);
  }
} catch (error) {
  for (const entry of children) {
    const output = entry.output.replaceAll(secret, "<stub-secret>").replace(/\/t\/[^/\s]+\/mcp/g, "/t/<token>/mcp");
    console.error(`${entry.label}:\n${output}`);
  }
  throw error;
} finally {
  for (const entry of children.reverse()) stop(entry);
  rmSync(state, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
}
