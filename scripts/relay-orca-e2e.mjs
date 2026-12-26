import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { cpSync, existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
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
  options: {
    orca: { type: "string", default: "orca" }, "test-bot": { type: "string" }, sender: { type: "string" },
    worker: { type: "string" }, "orca-targets": { type: "string" },
  },
});
const target = options["test-bot"]?.toLowerCase();
const probe = options.worker?.match(/^([a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12})\/(ctx_[A-Za-z0-9_-]+)$/i);
assert.ok(options.worker === undefined || probe, "--worker must be <bot UUID>/<dispatch id>");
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
  // The Worker imports protocol/tools.json from the repository root (src/../../protocol).
  cpSync(join(root, "protocol"), join(state, "protocol"), { recursive: true });
  const emptyEnv = join(state, "empty.env");
  writeFileSync(emptyEnv, "# isolated local E2E\n");
  const remote = `http://127.0.0.1:${workerPort}`;
  start("Wrangler", process.execPath, [wrangler, "dev", "--local", "--ip", "127.0.0.1",
    "--port", String(workerPort), "--inspector-ip", "127.0.0.1", "--inspector-port", String(inspectorPort),
    "--persist-to", join(state, "worker-data"), "--env-file", emptyEnv,
    "--infer-origin-from-routes=false", "--show-interactive-dev-session=false",
    "--var", "DEVICE_AUTH:stub", "--var", `DEVICE_AUTH_STUB_CLIENT_ID:${runID}`,
    "--var", `DEVICE_AUTH_STUB_CLIENT_SECRET:${secret}`], {
    cwd: worker, env: { ...env, CLOUDFLARE_LOAD_DEV_VARS_FROM_DOT_ENV: "false", WRANGLER_SEND_METRICS: "false" },
  });
  await waitFor("local Worker health", () => healthy(remote + "/healthz"));

  start("relayd", daemon, ["run", "--url", remote.replace("http:", "ws:") + "/device/ws",
    "--state-dir", join(state, "daemon"), "--mcp-addr", `127.0.0.1:${mcpPort}`,
    "--orca", options.orca, "--device-name", "relay-orca-e2e", "--register-tools=false",
    // The executors file production uses, so reads go through the same executors.
    ...(options["orca-targets"] ? ["--orca-targets", options["orca-targets"]] : []),
    ...(target ? ["--orca-from", options.sender, "--sanitize-orca-env"] : [])], {
    env: { ...env, AGENT_RELAY_CLIENT_ID: runID, AGENT_RELAY_CLIENT_SECRET: secret },
  });
  // The E2E client is an MCP client of the Remote MCP device on the Duet mount
  // (the generic /mcp/<agent> route is retired).
  const mcp = remote + "/duet/mcp";
  const initialized = await call(mcp, "initialize", { protocolVersion: "2025-06-18",
    capabilities: {}, clientInfo: { name: "relay-orca-e2e", version: "1" } });
  assert.equal(initialized.serverInfo.name, "agent-relay");
  // The daemon is the only WebSocket device this isolated Worker has.
  const agents = await waitFor("real Orca bots declared by the daemon, seen through the Remote MCP device", async () => {
    const listed = await tool(mcp, "list_agents");
    const fromDaemon = listed.agents.filter((agent) => agent.device_id.startsWith("ws:"));
    return fromDaemon.length > 0 ? fromDaemon : null;
  });
  const deviceId = agents[0].device_id;
  await tool(mcp, "send_message", { to: `${deviceId}/${randomUUID()}`, body: "Unknown E2E agent" }, "unknown_agent");
  await tool(mcp, "send_message", { to: "ws:nowhere/x", body: "Unknown E2E device" }, "device_unreachable");
  assert.deepEqual((await tool(mcp, "list_messages", { box: "sent" })).messages, []);
  console.log(`PASS: real Wrangler/workerd, Remote MCP device, daemon, WebSocket, Orca CLI inventory (${agents.length} agents), and both refusals.`);

  // The Orca device's read tools, through call_device_tool. They only read Orca.
  const declaredTools = (await tool(mcp, "get_device_tools", { device: deviceId })).tools.map((entry) => entry.name);
  assert.deepEqual([...declaredTools].sort(), ["get_item", "get_worker", "list_items"]);
  const deviceTool = async (name, args) => {
    const answer = (await tool(mcp, "call_device_tool", { device: deviceId, tool: name, arguments: args })).result;
    assert.notEqual(answer.isError, true, `${name}: ${answer.content?.[0]?.text}`);
    return answer.structuredContent;
  };
  const listed = await deviceTool("list_items", {});
  assert.deepEqual(listed.bots.map((bot) => bot.bot).sort(), agents.map((agent) => agent.agent_id).sort());
  const readable = listed.bots.filter((bot) => bot.ok);
  assert.ok(readable.length > 0, `no bot could be read: ${JSON.stringify(listed.bots.map((bot) => bot.error))}`);
  // get_item and get_worker for one item of every readable bot, so bots on a
  // paired server are read through the daemon too (design U3).
  const reads = [];
  for (const bot of readable) {
    const item = bot.items.find((entry) => entry.workers.length > 0) ?? bot.items[0];
    if (!item) continue;
    const shown = await deviceTool("get_item", { bot: bot.bot, item: item.number });
    assert.equal(shown.item.number, item.number);
    assert.equal(typeof shown.item.description, "string");
    reads.push(`${bot.name}: get_item #${item.number} (${shown.events.length} events)`);
  }
  // get_worker for every running worker, as Agent Briefing's DependencyBoard reads
  // them, and for --worker (a throwaway worker, read through a bot on the same
  // Orca host). Each answers whether it waits on a human.
  const waits = [];
  const readWorker = async (bot, dispatch) => {
    const state = await deviceTool("get_worker", { bot: bot.bot, dispatch });
    assert.equal(typeof state.state, "string");
    assert.ok(["yes", "no", "unknown"].includes(state.waiting_on_human), `get_worker ${dispatch}: ${JSON.stringify(state)}`);
    waits.push(`${bot.name} ${dispatch} (${state.liveness ?? "?"}, ${state.activity ?? "?"}, waiting_on_human ${state.waiting_on_human})`);
    return state;
  };
  for (const bot of readable) {
    for (const item of bot.items) {
      for (const worker of item.workers.filter((entry) => entry.state === "working")) await readWorker(bot, worker.dispatch);
    }
  }
  // The same waits in one call, as Agent Briefing's DependencyBoard reads them.
  const withWaits = await deviceTool("list_items", { worker_waits: true });
  const inOneCall = withWaits.bots.flatMap((bot) => bot.items.flatMap((item) => item.workers.filter((entry) => entry.state === "working")));
  for (const entry of inOneCall) assert.ok(["yes", "no", "unknown"].includes(entry.waiting_on_human), `list_items worker_waits: ${JSON.stringify(entry)}`);
  waits.push(`list_items worker_waits: ${inOneCall.map((entry) => `${entry.dispatch} ${entry.waiting_on_human}`).join(", ") || "no worker is running"}`);
  if (probe) {
    const host = listed.bots.find((bot) => bot.bot.toLowerCase() === probe[1].toLowerCase());
    assert.ok(host, `--worker: no declared bot ${probe[1]}`);
    await readWorker(host, probe[2]);
  }
  const detail = reads.length === 0 ? "no bot has an open item, so get_item was not called" : reads.join("; ");
  const workers = waits.length === 0 ? "no worker is running" : waits.join("; ");
  console.log(`PASS: get_device_tools lists the three read tools; list_items read ${readable.length} of ${listed.bots.length} bots; ${detail}; get_worker: ${workers}.`);

  if (target === undefined) {
    console.log("STOPPED BEFORE DELIVERY: no dedicated test Bot and test sender were supplied.");
  } else {
    const matching = agents.filter((agent) => agent.name === testBotName);
    assert.equal(matching.length, 1, `Expected exactly one Bot named "${testBotName}".`);
    assert.equal(matching[0].agent_id.toLowerCase(), target, "The test Bot name and UUID must both match.");
    const marker = `relay-e2e-${runID}`;
    const args = {
      to: matching[0].agent,
      subject: "Agent Relay E2E",
      body: `This is a loopback test of message delivery. No answer is needed: ${marker}.`,
      idempotency_key: runID,
    };
    const first = await tool(mcp, "send_message", args);
    const second = await tool(mcp, "send_message", args);
    const id = first.message.message_id;
    assert.equal(first.idempotent_replay, false);
    assert.equal(second.idempotent_replay, true);
    assert.equal(second.message.message_id, id);
    await tool(mcp, "send_message", { ...args, body: marker }, "idempotency_conflict");

    // The daemon reads the bot's inbox, hands the notification to Orca, and then
    // records it with mark_notified; it never acknowledges, so the sender sees
    // the message notified (read only once the bot acknowledges it).
    await waitFor("hand-over to the test Bot (message notified)", async () => {
      const current = await tool(mcp, "get_message", { message_id: id });
      return ["notified", "read"].includes(current.message.state) ? current : null;
    }, 180_000);
    assert.equal((await tool(mcp, "list_messages", { box: "sent" })).messages.length, 1);
    console.log(`PASS: one hand-over of ${id} to the test Bot, including replay and conflict checks.`);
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
