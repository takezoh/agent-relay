// The decide failure paths, end to end in an isolated environment:
//
//   real:     the router (Wrangler/workerd, stub device auth), relayd built
//             from this checkout (killed and restarted on its state dir), the
//             call_device_tool path, and Agent Auth's own approval rules
//             (api, object, state, page) from an agent-auth checkout;
//   stand-in: Access (an exact client-id match) and the Durable Object
//             runtime, in scripts/e2e/agent-auth-local.mjs; Orca, as
//             scripts/e2e/fake-orca.mjs, because no test bot may take a
//             decision. Nothing reaches a real Orca or a real Agent Auth.
//
// node scripts/relay-decide-e2e.mjs --agent-auth <agent-auth checkout>
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import { cpSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

const root = fileURLToPath(new URL("../", import.meta.url));
const server = join(root, "server");
const wrangler = join(server, "node_modules", "wrangler", "bin", "wrangler.js");
const windows = process.platform === "win32";
const { values: options } = parseArgs({ options: { "agent-auth": { type: "string" }, briefing: { type: "string" } } });
assert.ok(options["agent-auth"], "Pass --agent-auth <checkout of the agent-auth repository>.");

const env = Object.fromEntries(Object.entries(process.env).filter(([name]) => !/^(AGENT_RELAY_|CLOUDFLARE_|WRANGLER_|ORCA_BIN$)/i.test(name)));
const children = [];

function start(label, command, args, settings = {}) {
  const child = spawn(command, args, { cwd: root, env, stdio: ["ignore", "pipe", "pipe"], detached: !windows, ...settings });
  const entry = { child, label, output: "", stopped: null };
  children.push(entry);
  child.on("error", (error) => { entry.stopped = error.message; });
  child.on("exit", (code, signal) => { entry.stopped = signal ?? code; });
  for (const stream of [child.stdout, child.stderr]) {
    stream.setEncoding("utf8");
    stream.on("data", (chunk) => { entry.output = (entry.output + chunk).slice(-20_000); });
  }
  return entry;
}

function stop(entry) {
  entry.watch = false;
  if (!entry.child.pid || entry.stopped !== null) return;
  try {
    if (windows) execFileSync("taskkill.exe", ["/pid", String(entry.child.pid), "/T", "/F"], { stdio: "ignore", timeout: 5000 });
    else process.kill(-entry.child.pid, "SIGKILL");
  } catch {
    // Already gone.
  }
  entry.stopped = "killed";
}

async function waitFor(label, probe, timeout = 30_000) {
  const deadline = Date.now() + timeout;
  do {
    for (const entry of children) if (entry.watch) assert.equal(entry.stopped, null, `${entry.label} exited: ${entry.stopped}`);
    const value = await probe();
    if (value) return value;
    await delay(250);
  } while (Date.now() < deadline);
  throw new Error(`Timed out waiting for ${label}`);
}

async function reservePort() {
  const listener = createServer();
  await new Promise((resolve, reject) => {
    listener.once("error", reject);
    listener.listen(0, "127.0.0.1", resolve);
  });
  return listener;
}

const state = mkdtempSync(join(tmpdir(), "relay-decide-e2e-"));
const runID = randomUUID();
const secret = randomUUID();
const approver = "relay-decide-e2e-approver";
const headers = { "CF-Access-Client-Id": runID, "CF-Access-Client-Secret": secret, "Content-Type": "application/json", Accept: "application/json, text/event-stream" };
let rpcID = 0;

async function call(url, method, params = {}) {
  const id = ++rpcID;
  const response = await fetch(url, { method: "POST", headers, redirect: "error", signal: AbortSignal.timeout(30_000), body: JSON.stringify({ jsonrpc: "2.0", id, method, params }) });
  assert.ok(response.ok, `${method}: HTTP ${response.status}`);
  const rpc = await response.json();
  assert.equal(rpc.error, undefined, JSON.stringify(rpc.error));
  return rpc.result;
}

async function healthy(url) {
  try {
    return (await fetch(url, { signal: AbortSignal.timeout(1000), redirect: "error" })).ok;
  } catch {
    return false;
  }
}

// ------------------------------------------------------------- stand-in Orca

const orcaDir = join(state, "orca");
mkdirSync(orcaDir);
const BOT = { id: randomUUID(), name: "Relay Decide E2E", agent: "claude", paused: false, linked: [], specialty: "", chats: { count: 1, home: true } };
const DOWN = { id: randomUUID(), name: "Relay Paired Down", agent: "claude", paused: false, linked: [], specialty: "", chats: { count: 1, home: true }, server: { name: "paired-down", on: "paired-down" } };
const now = Date.now();
const item = (number) => ({
  uid: randomUUID(), number, title: `Decide case ${number}`, status: "needs_you", version: 1, lastEventId: `e${number}`,
  description: "", createdAt: now, updatedAt: now, lastActivityAt: now,
  question: { eventId: `e${number}`, gist: `Pick for case ${number}`, text: `Pick for case ${number}.`, decisions: [{ question: "Which one?", replies: [{ label: "Alpha", recommended: true }, { label: "Beta", recommended: false }] }] },
});
const orcaState = { bots: [BOT, DOWN], items: { [BOT.name]: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14].map(item), [DOWN.name]: [item(50)] }, modes: { downBots: [DOWN.name] } };
const writeOrca = () => writeFileSync(join(orcaDir, "state.json"), JSON.stringify(orcaState));
writeOrca();
const setMode = (modes) => {
  orcaState.modes = { ...orcaState.modes, ...modes };
  writeOrca();
};
const readJson = (name) => {
  try {
    return JSON.parse(readFileSync(join(orcaDir, name), "utf8"));
  } catch {
    return [];
  }
};
const sendsFor = (number) => readJson("sends.json").filter((entry) => entry.item === number);

// ------------------------------------------------------------------- the run

let relayd;
try {
  const daemon = join(state, windows ? "relayd.exe" : "relayd");
  execFileSync("go", ["build", "-o", daemon, "./daemon/cmd/relayd"], { cwd: root, stdio: "inherit", timeout: 180_000 });
  // relayd execs one program as Orca: a shim that runs the stand-in with Node.
  const shimDir = join(state, "shim");
  mkdirSync(shimDir);
  writeFileSync(join(shimDir, "main.go"), `package main

import (
	"errors"
	"os"
	"os/exec"
)

func main() {
	cmd := exec.Command(os.Getenv("FAKE_ORCA_NODE"), append([]string{os.Getenv("FAKE_ORCA_SCRIPT")}, os.Args[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		os.Exit(1)
	}
}
`);
  const shim = join(state, windows ? "fake-orca.exe" : "fake-orca");
  execFileSync("go", ["build", "-o", shim, "main.go"], { cwd: shimDir, stdio: "inherit", timeout: 120_000, env: { ...process.env, GO111MODULE: "off" } });

  const listeners = await Promise.all([reservePort(), reservePort(), reservePort(), reservePort()]);
  const [workerPort, inspectorPort, mcpPort, authPort] = listeners.map((listener) => listener.address().port);
  await Promise.all(listeners.map((listener) => new Promise((resolve) => listener.close(resolve))));

  const worker = join(state, "worker");
  cpSync(join(server, "src"), join(worker, "src"), { recursive: true });
  cpSync(join(server, "wrangler.toml"), join(worker, "wrangler.toml"));
  cpSync(join(root, "protocol"), join(state, "protocol"), { recursive: true });
  const emptyEnv = join(state, "empty.env");
  writeFileSync(emptyEnv, "# isolated local E2E\n");
  const remote = `http://127.0.0.1:${workerPort}`;
  const router = start("Wrangler", process.execPath, [wrangler, "dev", "--local", "--ip", "127.0.0.1", "--port", String(workerPort),
    "--inspector-ip", "127.0.0.1", "--inspector-port", String(inspectorPort), "--persist-to", join(state, "worker-data"), "--env-file", emptyEnv,
    "--infer-origin-from-routes=false", "--show-interactive-dev-session=false",
    "--var", "DEVICE_AUTH:stub", "--var", `DEVICE_AUTH_STUB_CLIENT_ID:${runID}`, "--var", `DEVICE_AUTH_STUB_CLIENT_SECRET:${secret}`], {
    cwd: worker, env: { ...env, CLOUDFLARE_LOAD_DEV_VARS_FROM_DOT_ENV: "false", WRANGLER_SEND_METRICS: "false" },
  });
  router.watch = true;
  await waitFor("local Worker health", () => healthy(remote + "/healthz"), 60_000);

  const authOrigin = `http://127.0.0.1:${authPort}`;
  const auth = start("agent-auth-local", process.execPath, [join(root, "scripts", "e2e", "agent-auth-local.mjs"),
    "--agent-auth", options["agent-auth"], "--port", String(authPort), "--client-id", runID, "--approver", approver]);
  auth.watch = true;
  await waitFor("local Agent Auth", () => auth.output.includes("listening"), 60_000);
  const authCall = async (path, body) => (await fetch(authOrigin + path, { method: body === undefined ? "GET" : "POST", body: body === undefined ? undefined : JSON.stringify(body) })).json();

  const startDaemon = () => {
    const entry = start("relayd", daemon, ["run", "--url", remote.replace("http:", "ws:") + "/device/ws",
      "--state-dir", join(state, "daemon"), "--mcp-addr", `127.0.0.1:${mcpPort}`, "--orca", shim,
      "--device-name", "relay-decide-e2e", "--register-tools=false", "--send-timeout", "3s",
      "--agent-auth-origin", authOrigin, "--agent-auth-approver", approver,
      "--briefing-caller", `ws:${runID}:agent-briefing/briefing`], {
      env: { ...env, AGENT_RELAY_CLIENT_ID: runID, AGENT_RELAY_CLIENT_SECRET: secret, FAKE_ORCA_DIR: orcaDir, FAKE_ORCA_NODE: process.execPath, FAKE_ORCA_SCRIPT: join(root, "scripts", "e2e", "fake-orca.mjs") },
    });
    entry.watch = true;
    return entry;
  };
  relayd = startDaemon();

  const mcp = remote + "/duet/mcp";
  await call(mcp, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "relay-decide-e2e", version: "1" } });
  const tool = async (name, args) => {
    const result = await call(mcp, "tools/call", { name, arguments: args });
    assert.equal(result.isError, false, `${name}: ${result.content?.[0]?.text}`);
    return result.structuredContent;
  };
  const deviceId = await waitFor("the daemon's device", async () => {
    const listed = await tool("list_agents", {});
    return listed.agents.find((agent) => agent.device_id.startsWith("ws:"))?.device_id;
  }, 60_000);
  await waitFor("decide declared", async () => (await tool("get_device_tools", { device: deviceId })).tools.some((entry) => entry.name === "decide"), 60_000);
  const device = async (name, args, requestId) => {
    const answer = await tool("call_device_tool", { device: deviceId, tool: name, arguments: args, ...(requestId ? { request_id: requestId } : {}) });
    return answer.result;
  };
  const decide = async (number, requestId) => {
    const answer = await device("decide", { decisions: [{ bot: BOT.id, item: number, question_event: `e${number}`, answers: [{ ask: 0, choices: ["Alpha"] }] }] }, requestId);
    assert.notEqual(answer.isError, true, `decide ${number}: ${answer.content?.[0]?.text}`);
    return answer.structuredContent;
  };
  // Reads only: retried while the router still routes to a daemon that was just killed.
  const read = (name, args) => waitFor(`${name} to answer`, async () => {
    const result = await call(mcp, "tools/call", { name: "call_device_tool", arguments: { device: deviceId, tool: name, arguments: args } });
    return result.isError ? null : result.structuredContent.result;
  }, 60_000);
  const status = async (approvalId) => (await read("decide", { approval_id: approvalId })).structuredContent;
  const settled = (approvalId, accept, timeout = 60_000) => waitFor(`approval ${approvalId} to settle`, async () => {
    const current = await status(approvalId);
    return accept(current) ? current : null;
  }, timeout);
  const outcomeOf = (current) => current.results?.[0]?.outcome;
  const results = [];
  const pass = (name, detail) => {
    results.push(name);
    console.log(`PASS: ${name}: ${detail}`);
  };

  // 1. A retried first call with the same request_id returns the same approval.
  const requestId = `req-${randomBytes(8).toString("hex")}`;
  const first = await decide(1, requestId);
  const again = await decide(1, requestId);
  assert.equal(again.approval_id, first.approval_id);
  assert.equal((await authCall("/_test/records")).length, 1);
  await authCall(`/_test/decide/${first.approval_id}`, { decision: "approved" });
  const one = await settled(first.approval_id, (current) => current.status === "completed");
  assert.equal(outcomeOf(one), "sent");
  assert.equal(sendsFor(1).length, 1);
  pass("request_id retry", "two decide calls with one request_id made one approval; one hand-off after approval");

  // 2. A restart while pending keeps watching, and sends once on approval.
  const pending = await decide(2);
  stop(relayd);
  relayd = startDaemon();
  assert.equal((await status(pending.approval_id)).status, "pending");
  await authCall(`/_test/decide/${pending.approval_id}`, { decision: "approved" });
  const two = await settled(pending.approval_id, (current) => current.status === "completed");
  assert.equal(outcomeOf(two), "sent");
  assert.equal(sendsFor(2).length, 1);
  pass("restart while pending", "relayd killed and restarted on its state dir; the approval was still pending, then sent once");

  // 3. A restart while sending resends from the saved copy with the same retry key; Orca replays it.
  setMode({ send: "slow", slowMs: 8000 });
  const sending = await decide(3);
  await authCall(`/_test/decide/${sending.approval_id}`, { decision: "approved" });
  await waitFor("the send to start", () => readJson("attempts.json").length > readJson("sends.json").length - 1 && sendsFor(3).length === 1, 30_000);
  stop(relayd);
  setMode({ send: "ok" });
  relayd = startDaemon();
  const three = await settled(sending.approval_id, (current) => current.status === "completed", 90_000);
  const retries = new Set(readJson("attempts.json").filter((entry) => sendsFor(3).some((sent) => sent.retry === entry.retry)).map((entry) => entry.retry));
  assert.equal(sendsFor(3).length, 1, "one message for case 3");
  assert.equal(retries.size, 1, "every attempt for case 3 used one retry key");
  const resent = readJson("attempts.json").filter((entry) => retries.has(entry.retry)).length;
  assert.ok(resent >= 2, `case 3 was sent again after the restart (${resent} attempts)`);
  pass("restart while sending", `relayd killed mid-send; after restart it sent again with the same --retry-request (${resent} attempts), one message (outcome ${outcomeOf(three)})`);

  // 4. Approved just before expiry, read after it: nothing is sent.
  const late = await decide(4);
  const record = (await authCall("/_test/records")).find((entry) => entry.id === late.approval_id);
  await authCall("/_test/hold", {});
  await authCall("/_test/clock", { offsetMs: record.expiresAt - Date.now() - 1000 });
  assert.equal((await authCall(`/_test/decide/${late.approval_id}`, { decision: "approved" })).status, 303);
  await authCall("/_test/clock", { offsetMs: record.expiresAt - Date.now() + 1000 });
  await authCall("/_test/release", {});
  const four = await settled(late.approval_id, (current) => current.status !== "pending");
  await authCall("/_test/clock", { offsetMs: 0 });
  assert.equal(four.status, "expired");
  assert.equal(sendsFor(4).length, 0);
  pass("approval read after its expiry", "approved one second before expiry, read one second after: expired, nothing sent");

  // 5. A send whose outcome stays unknown after three tries keeps the question closed.
  setMode({ send: "hang" });
  const unknown = await decide(5);
  await authCall(`/_test/decide/${unknown.approval_id}`, { decision: "approved" });
  const five = await settled(unknown.approval_id, (current) => current.status === "completed", 120_000);
  setMode({ send: "ok" });
  const tries = readJson("attempts.json").slice(-3);
  assert.equal(outcomeOf(five), "unknown");
  assert.equal(new Set(tries.map((entry) => entry.retry)).size, 1);
  assert.equal(sendsFor(5).length, 0);
  const again5 = await device("decide", { decisions: [{ bot: BOT.id, item: 5, question_event: "e5", answers: [{ ask: 0, choices: ["Beta"] }] }] });
  assert.equal(again5.isError, true, "a question whose send may have arrived stays closed");
  pass("send outcome unknown", `three tries with one --retry-request timed out: outcome unknown, nothing recorded, deciding again is refused (${again5.structuredContent?.error?.code ?? again5.content?.[0]?.text})`);

  // 6. While Orca cannot be read, the approved decision waits and does not use up the approval.
  const waiting = await decide(6);
  setMode({ reads: "fail" });
  await authCall(`/_test/decide/${waiting.approval_id}`, { decision: "approved" });
  await delay(8000);
  assert.equal(sendsFor(6).length, 0, "nothing sent while Orca cannot be read");
  assert.notEqual((await status(waiting.approval_id)).status, "completed");
  setMode({ reads: "ok" });
  const six = await settled(waiting.approval_id, (current) => current.status === "completed", 60_000);
  assert.equal(outcomeOf(six), "sent");
  assert.equal(sendsFor(6).length, 1);
  pass("Orca unreadable", "an approved decision waited while Orca could not be read, then sent once");

  // 7. A bot on a paired server that is down reads as not read, and the other bot still reads.
  const listed = (await read("list_items", {})).structuredContent;
  const down = listed.bots.find((entry) => entry.bot.toLowerCase() === DOWN.id.toLowerCase());
  const up = listed.bots.find((entry) => entry.bot.toLowerCase() === BOT.id.toLowerCase());
  assert.equal(down?.ok, false);
  assert.equal(up?.ok, true);
  pass("paired server down", `list_items: the paired bot reads ok:false (${down.error?.code}), the other ok:true; Agent Briefing shows the first as "Not read"`);

  // ------------------------------------------------------- direct answers

  await waitFor("answer declared", async () => (await tool("get_device_tools", { device: deviceId })).tools.some((entry) => entry.name === "answer"), 60_000);
  const recordsBaseline = (await authCall("/_test/records")).length;
  const directLastLine = "The owner chose this answer on Agent Briefing's screen.";
  const lastLine = (body) => body.trimEnd().split(/\r?\n/).at(-1);
  const newKey = () => randomBytes(16).toString("hex");
  const directArgs = (number, event, label = "Alpha") => ({
    decisions: [{ bot: BOT.id, item: number, question_event: event, answers: [{ ask: 0, choices: [label] }] }],
  });
  const openDevice = async (host, agent = "briefing") => {
    const socket = new WebSocket(remote.replace(/^http:/, "ws:") + "/device/ws", {
      headers: { "CF-Access-Client-Id": runID, "CF-Access-Client-Secret": secret, "X-Relay-Host": host },
    });
    const pending = new Map();
    let seq = 0;
    const id = await new Promise((welcomeResolve, welcomeReject) => {
      socket.addEventListener("error", welcomeReject);
      socket.addEventListener("open", () => {
        socket.send(JSON.stringify({
          type: "hello", protocol: 1, observed_at: new Date().toISOString(),
          device: { name: `relay-decide-e2e-${host}`, platform: "test", version: "0" },
          agents: [{ agent_id: agent, name: host }],
        }));
      });
      socket.addEventListener("message", (event) => {
        let frame;
        try {
          frame = JSON.parse(String(event.data));
        } catch {
          return;
        }
        if (frame.type === "welcome") {
          welcomeResolve(frame.device_id);
        } else if (frame.type === "ping") {
          socket.send(JSON.stringify({ type: "pong" }));
        } else if (frame.type === "call_result" && pending.has(frame.call_id)) {
          const done = pending.get(frame.call_id);
          pending.delete(frame.call_id);
          done(frame);
        }
      });
    });
    return {
      deviceId: id,
      call(targetDevice, toolName, args, requestId) {
        const callId = `ingress_${++seq}_${Date.now()}`;
        const argsPayload = {
          device: targetDevice, tool: toolName, arguments: args,
          ...(requestId !== undefined ? { request_id: requestId } : {}),
        };
        return new Promise((done) => {
          pending.set(callId, (frame) => {
            if (!frame.ok) done({ ok: false, error: frame.error });
            else done({ ok: true, result: frame.result.result });
          });
          socket.send(JSON.stringify({ type: "call", call_id: callId, sender: { kind: "agent", agent_id: agent }, op: "call_device_tool", args: argsPayload }));
        });
      },
      close() {
        try {
          socket.close();
        } catch {
          // Already closed.
        }
      },
    };
  };
  const errorCodeOf = (mcpResult) => {
    if (mcpResult?.structuredContent?.error?.code !== undefined) return mcpResult.structuredContent.error.code;
    try {
      return JSON.parse(mcpResult?.content?.[0]?.text ?? "{}").error?.code;
    } catch {
      return undefined;
    }
  };
  const briefing = await openDevice("agent-briefing");
  const intruder = await openDevice("intruder");
  const answerCall = async (socket, args, requestId) => {
    const outcome = await socket.call(deviceId, "answer", args, requestId);
    if (!outcome.ok) return { ok: false, error: outcome.error };
    return { ok: true, result: outcome.result, structured: outcome.result?.structuredContent };
  };
  const pollAnswer = (socket, args, requestId, timeout = 60_000) =>
    waitFor(`answer ${requestId} to complete`, async () => {
      const outcome = await answerCall(socket, args, requestId);
      return outcome.ok && outcome.structured?.status === "completed" ? outcome : null;
    }, timeout);

  // 8. Only Agent Briefing's device may call answer.
  const foreignArgs = directArgs(8, "e8");
  const foreignKey = newKey();
  const duetForeign = await call(mcp, "tools/call", {
    name: "call_device_tool",
    arguments: { device: deviceId, tool: "answer", arguments: foreignArgs, request_id: foreignKey },
  });
  assert.equal(duetForeign.isError, true, "the duet MCP agent must be refused");
  assert.equal(errorCodeOf(duetForeign), "forbidden");
  const intruderOutcome = await answerCall(intruder, foreignArgs, foreignKey);
  assert.equal(intruderOutcome.ok, false, "the intruder device must be refused");
  assert.equal(intruderOutcome.error?.code, "forbidden");
  assert.equal(sendsFor(8).length, 0, "a refused caller must send nothing");
  assert.equal((await authCall("/_test/records")).length, recordsBaseline, "a refused caller must create no Agent Auth record");
  pass("answer foreign callers", "the duet MCP agent and an intruder device declaring briefing got forbidden, nothing was sent or recorded in Agent Auth");

  // 9. A direct send, then the same request_id again.
  const key8 = newKey();
  const args8 = directArgs(8, "e8");
  const first8 = await answerCall(briefing, args8, key8);
  assert.equal(first8.ok, true, `answer 8: ${first8.error?.message}`);
  assert.notEqual(first8.result?.isError, true, `answer 8: ${first8.result?.content?.[0]?.text}`);
  assert.ok(["sending", "completed"].includes(first8.structured?.status), `answer 8 status: ${first8.structured?.status}`);
  const settled8 = await pollAnswer(briefing, args8, key8);
  const result8 = settled8.structured.results.find((entry) => entry.item === 8);
  assert.equal(result8?.outcome, "sent");
  assert.ok(result8.message_id, "a sent result carries message_id");
  const sends8 = sendsFor(8);
  assert.equal(sends8.length, 1, "one send for item 8");
  assert.equal(sends8[0].item, 8);
  assert.equal(sends8[0].type, "question");
  assert.equal(lastLine(sends8[0].body), directLastLine);
  assert.ok(sends8[0].body.includes("The owner answered the question of event e8 on item #8:"));
  assert.equal((await authCall("/_test/records")).length, recordsBaseline, "a direct send creates no Agent Auth record");
  const repeat8 = await answerCall(briefing, args8, key8);
  assert.equal(repeat8.ok, true, `repeat answer 8: ${repeat8.error?.message}`);
  assert.notEqual(repeat8.result?.isError, true);
  assert.deepEqual(repeat8.structured, settled8.structured, "a repeat returns the same results");
  assert.equal(sendsFor(8).length, 1, "a repeat sends nothing");
  assert.equal((await authCall("/_test/records")).length, recordsBaseline, "a repeat creates no Agent Auth record");
  pass("answer direct send", "item 8 sent once with --item, send type question and the briefing last line; the same request_id returned the same result and sent nothing, with no Agent Auth record");

  // 10. A batch with one changed event: one stale card, one sent card.
  const item9 = orcaState.items[BOT.name].find((entry) => entry.number === 9);
  item9.lastEventId = "e99";
  item9.question.eventId = "e99";
  writeOrca();
  const key10 = newKey();
  const args9 = {
    decisions: [
      { bot: BOT.id, item: 9, question_event: "e9", answers: [{ ask: 0, choices: ["Alpha"] }] },
      { bot: BOT.id, item: 10, question_event: "e10", answers: [{ ask: 0, choices: ["Beta"] }] },
    ],
  };
  const first9 = await answerCall(briefing, args9, key10);
  assert.equal(first9.ok, true, `answer 9/10: ${first9.error?.message}`);
  assert.notEqual(first9.result?.isError, true, `answer 9/10: ${first9.result?.content?.[0]?.text}`);
  const settled9 = await pollAnswer(briefing, args9, key10);
  const outcome9 = Object.fromEntries(settled9.structured.results.map((entry) => [entry.item, entry.outcome]));
  assert.deepEqual(outcome9, { 9: "stale", 10: "sent" });
  assert.equal(sendsFor(9).length, 0, "the changed event sends nothing");
  assert.equal(sendsFor(10).length, 1, "the good card sends once");
  assert.equal(lastLine(sendsFor(10)[0].body), directLastLine);
  assert.equal(sendsFor(10)[0].type, "question");
  assert.equal(sendsFor(9).length, 0);
  assert.equal((await authCall("/_test/records")).length, recordsBaseline, "a stale/sent batch creates no Agent Auth record");
  pass("answer changed event", "one batch with item 9's event changed and item 10 good gave one stale result and one sent; only item 10 was sent, with no Agent Auth record");

  // 10b. Orca unreadable on a first call: not_sent and no record; the same key sends once later.
  const key14 = newKey();
  setMode({ reads: "fail" });
  const unread14 = await answerCall(briefing, directArgs(14, "e14"), key14);
  setMode({ reads: "ok" });
  assert.equal(unread14.ok, true, `answer 14: ${unread14.error?.message}`);
  assert.equal(unread14.result?.isError, true, "an unreadable Orca must refuse the call");
  assert.equal(unread14.result?.structuredContent?.error?.code, "not_sent");
  assert.equal(sendsFor(14).length, 0, "nothing sent while Orca could not be read");
  const settled14 = await pollAnswer(briefing, directArgs(14, "e14"), key14);
  assert.equal(settled14.structured.results.find((entry) => entry.item === 14)?.outcome, "sent");
  assert.equal(sendsFor(14).length, 1, "the same key sent once after Orca came back");
  pass("answer Orca unreadable", "a first call that could not read Orca answered not_sent with nothing sent and no record; the same key then sent item 14 once");

  // 11. Held in both orders against decide.
  const pending11 = await decide(11);
  const recordsWithPending11 = (await authCall("/_test/records")).length;
  assert.equal(recordsWithPending11, recordsBaseline + 1, "the pending decide created one approval");
  const key11 = newKey();
  const args11 = directArgs(11, "e11");
  const held11 = await answerCall(briefing, args11, key11);
  assert.equal(held11.ok, true, `answer 11: ${held11.error?.message}`);
  assert.equal(held11.structured?.status, "completed");
  assert.equal(held11.structured?.results?.length, 1);
  assert.equal(held11.structured.results[0].item, 11);
  assert.equal(held11.structured.results[0].outcome, "failed");
  assert.ok(held11.structured.results[0].error?.includes("already has a decision waiting or sent"));
  assert.equal(sendsFor(11).length, 0, "a held card sends nothing");
  assert.equal((await authCall("/_test/records")).length, recordsWithPending11, "a held direct card creates no Agent Auth record");

  const key12 = newKey();
  const args12 = directArgs(12, "e12");
  const first12 = await answerCall(briefing, args12, key12);
  assert.equal(first12.ok, true, `answer 12: ${first12.error?.message}`);
  const settled12 = await pollAnswer(briefing, args12, key12);
  assert.equal(settled12.structured.results.find((entry) => entry.item === 12)?.outcome, "sent");
  assert.equal(sendsFor(12).length, 1, "one send for item 12");
  const refused12 = await briefing.call(deviceId, "decide", { decisions: [{ bot: BOT.id, item: 12, question_event: "e12", answers: [{ ask: 0, choices: ["Beta"] }] }] });
  assert.equal(refused12.ok, true);
  assert.equal(refused12.result?.isError, true, "decide on a direct record must be refused");
  assert.equal(refused12.result?.structuredContent?.error?.code, "already_decided");
  assert.equal(refused12.result?.structuredContent?.error?.approval_id, `direct-${key12}`);
  assert.equal(sendsFor(12).length, 1, "the refused decide sends nothing");
  assert.equal((await authCall("/_test/records")).length, recordsWithPending11, "the refused decide creates no Agent Auth record");
  pass("answer held cards", `decide pending on 11 made the direct card fail with no send; a direct send on 12 made decide refused already_decided naming direct-${key12}; no Agent Auth record was added`);

  // 12. Killed mid-send, then restarted: one delivery, one retry key.
  setMode({ send: "slow", slowMs: 8000 });
  const key13 = newKey();
  const args13 = directArgs(13, "e13");
  const first13 = await answerCall(briefing, args13, key13);
  assert.equal(first13.ok, true, `answer 13: ${first13.error?.message}`);
  assert.notEqual(first13.result?.isError, true);
  await waitFor("the direct send to start", () => sendsFor(13).length === 1, 30_000);
  const retry13 = sendsFor(13)[0].retry;
  assert.ok(retry13, "the direct send carries a --retry-request key");
  stop(relayd);
  setMode({ send: "ok" });
  relayd = startDaemon();
  const settled13 = await waitFor("answer 13 to complete after restart", async () => {
    const outcome = await answerCall(briefing, args13, key13);
    return outcome.ok && outcome.structured?.status === "completed" ? outcome : null;
  }, 90_000);
  const sends13 = sendsFor(13);
  assert.equal(sends13.length, 1, "one delivery for item 13 after restart");
  const retries13 = new Set(sends13.map((entry) => entry.retry));
  assert.equal(retries13.size, 1, "one retry key for item 13");
  const attempts13 = readJson("attempts.json").filter((entry) => entry.retry === retry13);
  assert.ok(attempts13.length >= 2, `the resumed send tried again (${attempts13.length} attempts)`);
  assert.equal(settled13.structured.results.find((entry) => entry.item === 13)?.outcome, "sent");
  assert.equal(settled13.structured.results.find((entry) => entry.item === 13)?.message_id, sends13[0].messageId);
  assert.equal(lastLine(sends13[0].body), directLastLine);
  assert.equal((await authCall("/_test/records")).length, recordsWithPending11, "the restarted direct send creates no Agent Auth record");
  pass("answer restart while sending", `relayd killed mid-send and restarted completed item 13 with one delivery and one retry key (${attempts13.length} attempts)`);

  briefing.close();
  intruder.close();

  // ------------------------------------------- agent-briefing send chain

  if (options.briefing) {
    for (const entry of orcaState.items[BOT.name]) {
      if (entry.status === "needs_you") entry.status = "done";
    }
    const chainItems = [20, 21];
    for (const number of chainItems) {
      orcaState.items[BOT.name].push({
        uid: randomUUID(), number, title: `Chain case ${number}`, status: "needs_you", version: 1, lastEventId: `e${number}`,
        description: "", createdAt: now, updatedAt: now, lastActivityAt: now,
        question: { eventId: `e${number}`, gist: `Pick for chain ${number}`, text: `Pick for chain ${number}.`, decisions: [{ question: "Which one?", replies: [{ label: "Alpha", recommended: true }, { label: "Beta", recommended: false }] }] },
      });
    }
    writeOrca();
    const recordsBeforeSpec = await authCall("/_test/records");
    const beforeIDs = new Set(recordsBeforeSpec.map((entry) => entry.id));
    const briefingDir = resolve(options.briefing);
    const specEnv = {
      ...env,
      RELAY_URL: remote.replace(/^http:/, "ws:"),
      RELAY_CLIENT_ID: runID,
      RELAY_CLIENT_SECRET: secret,
      ORCA_DEVICE_ID: deviceId,
      CHAIN_BOT: BOT.id,
      CHAIN_ITEMS: JSON.stringify(chainItems),
      FAKE_ORCA_DIR: orcaDir,
    };
    try {
      execFileSync(process.execPath, ["node_modules/vitest/vitest.mjs", "run", "--config", "test/e2e/vitest.config.ts", "test/e2e/send-chain.spec.ts"], {
        cwd: briefingDir, env: specEnv, stdio: "inherit", timeout: 300_000,
      });
    } catch (error) {
      throw new Error(`agent-briefing send-chain spec failed: ${error.message}`);
    }
    const chainSends = readJson("sends.json").filter((entry) => chainItems.includes(entry.item));
    const sentChain = chainItems.filter((number) => chainSends.some((entry) => entry.item === number));
    assert.ok(sentChain.length > 0, "the send-chain spec sent no chain item");
    for (const number of sentChain) {
      const entries = chainSends.filter((entry) => entry.item === number);
      assert.equal(entries.length, 1, `exactly one send for chain item ${number}`);
      const [entry] = entries;
      assert.equal(entry.item, number);
      assert.equal(entry.type, "question");
      assert.equal(lastLine(entry.body), directLastLine);
    }
    const recordsAfterSpec = await authCall("/_test/records");
    const newRecords = recordsAfterSpec.filter((entry) => !beforeIDs.has(entry.id));
    assert.ok(newRecords.length <= 1, `the chain spec created ${newRecords.length} Agent Auth records, want at most the model-path approval`);
    for (const record of newRecords) {
      assert.equal(record.result, undefined, "no model-path approval in the chain spec was completed or sent");
    }
    pass("agent-briefing send chain", `${sentChain.length} chain item(s) sent once each with --item, send type question and the briefing last line; ${newRecords.length} pending Agent Auth record(s), none for the sent items`);

  }

  console.log(`ALL ${results.length} PASSED`);
} catch (error) {
  for (const entry of children) console.error(`--- ${entry.label}:\n${entry.output.replaceAll(secret, "<stub-secret>")}`);
  throw error;
} finally {
  for (const entry of children.reverse()) stop(entry);
  rmSync(state, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
}
