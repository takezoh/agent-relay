// The answer paths, end to end in an isolated environment:
//
//   real:     the router (Wrangler/workerd, stub device auth), relayd built
//             from this checkout (killed and restarted on its state dir), and
//             the call_device_tool path;
//   stand-in: Orca, as scripts/e2e/fake-orca.mjs, because no test bot may
//             take a decision. Nothing reaches a real Orca.
//
// With --briefing, agent-briefing's send-chain spec then sends from its screen
// path through this relay to the stand-in Orca.
//
// node scripts/relay-answer-e2e.mjs [--briefing <agent-briefing checkout>]
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash, randomBytes, randomUUID } from "node:crypto";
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
const { values: options } = parseArgs({ options: { briefing: { type: "string" } } });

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

const state = mkdtempSync(join(tmpdir(), "relay-answer-e2e-"));
const runID = randomUUID();
const secret = randomUUID();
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
const BOT = { id: randomUUID(), name: "Relay Answer E2E", agent: "claude", paused: false, linked: [], specialty: "", chats: { count: 1, home: true } };
const DOWN = { id: randomUUID(), name: "Relay Paired Down", agent: "claude", paused: false, linked: [], specialty: "", chats: { count: 1, home: true }, server: { name: "paired-down", on: "paired-down" } };
const now = Date.now();
const item = (number) => ({
  uid: randomUUID(), number, title: `Answer case ${number}`, status: "needs_you", version: 1, lastEventId: `e${number}`,
  description: "", createdAt: now, updatedAt: now, lastActivityAt: now,
  question: { eventId: `e${number}`, gist: `Pick for case ${number}`, text: `Pick for case ${number}.`, decisions: [{ question: "Which one?", replies: [{ label: "Alpha", recommended: true }, { label: "Beta", recommended: false }] }] },
});
const orcaState = { bots: [BOT, DOWN], items: { [BOT.name]: [1, 2, 3, 4, 5, 6, 30, 31, 32, 33, 34].map(item), [DOWN.name]: [item(50)] }, modes: { downBots: [DOWN.name] } };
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

// The retry key relayd passes to Orca for one send (orca.RetryRequestID).
const retryRequestID = (key, server = "") => {
  const b = createHash("sha256").update(`agent-relay/orca-send\0${key.trim()}\0${server.trim()}`).digest().subarray(0, 16);
  b[6] = (b[6] & 0x0f) | 0x50;
  b[8] = (b[8] & 0x3f) | 0x80;
  const h = b.toString("hex");
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20, 32)}`;
};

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

  // A state file as an earlier relayd left it: records waiting on an approval
  // page, one being sent after an approval, one sent, and one screen send cut
  // off after Orca took it.
  const daemonState = join(state, "daemon");
  mkdirSync(daemonState);
  const legacyKey = randomBytes(16).toString("hex");
  const legacyAt = Date.now() - 60 * 60 * 1000;
  const legacyInput = (number, caller = "cf:duet/duet") => JSON.stringify({
    caller,
    decisions: [{ bot: BOT.id.toLowerCase(), bot_name: BOT.name, item: number, title: `Answer case ${number}`, question_event: `e${number}`, answers: [{ ask: 0, question: "Which one?", choices: ["Alpha"] }] }],
  });
  const legacy = (id, number, status, extra = {}, caller) => ({
    approval_id: id, approval_url: id.startsWith("direct-") ? "" : `https://approval.example.invalid/a/${number}`,
    created_at: legacyAt, expires_at: legacyAt, updated_at: legacyAt, caller: caller ?? "cf:duet/duet",
    input: legacyInput(number, caller), status, ...extra,
  });
  const legacyRetry = retryRequestID(`orca.decide/direct-${legacyKey}/${BOT.id.toLowerCase()}/34`);
  writeFileSync(join(daemonState, "orca-decisions.json"), JSON.stringify({
    approvals: [
      legacy("1798000000030-00000000000000000000000000000030", 30, "pending"),
      legacy("1798000000031-00000000000000000000000000000031", 31, "expired"),
      legacy("1798000000032-00000000000000000000000000000032", 32, "completed", { operation: { tool: "orca.decide", input: legacyInput(32) }, results: [{ bot: BOT.id.toLowerCase(), item: 32, outcome: "sent", message_id: "msg_old" }], reported: true }),
      legacy("1798000000033-00000000000000000000000000000033", 33, "sending", { operation: { tool: "orca.decide", input: legacyInput(33) }, attempted: [`${BOT.id.toLowerCase()}/33`] }),
      legacy(`direct-${legacyKey}`, 34, "sending", { operation: { tool: "orca.answer", input: legacyInput(34, `ws:${runID}:agent-briefing/briefing`) }, attempted: [`${BOT.id.toLowerCase()}/34`], reported: true }, `ws:${runID}:agent-briefing/briefing`),
    ],
    requests: [{ key: "cf:duet/duet\u0000req-legacy", approval_id: "1798000000030-00000000000000000000000000000030", at: legacyAt }],
  }), { mode: 0o600 });
  // Orca already holds the cut-off send of item 34 under its retry key.
  writeFileSync(join(orcaDir, "sends.json"), JSON.stringify([{ retry: legacyRetry, to: `bot:${BOT.id}`, item: 34, type: "question", subject: "Owner decision on item #34", body: "", messageId: "msg_legacy" }]));

  const listeners = await Promise.all([reservePort(), reservePort(), reservePort()]);
  const [workerPort, inspectorPort, mcpPort] = listeners.map((listener) => listener.address().port);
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

  const startDaemon = () => {
    const entry = start("relayd", daemon, ["run", "--url", remote.replace("http:", "ws:") + "/device/ws",
      "--state-dir", daemonState, "--mcp-addr", `127.0.0.1:${mcpPort}`, "--orca", shim,
      "--device-name", "relay-answer-e2e", "--register-tools=false", "--send-timeout", "3s",
      "--briefing-caller", `ws:${runID}:agent-briefing/briefing`], {
      env: { ...env, AGENT_RELAY_CLIENT_ID: runID, AGENT_RELAY_CLIENT_SECRET: secret, FAKE_ORCA_DIR: orcaDir, FAKE_ORCA_NODE: process.execPath, FAKE_ORCA_SCRIPT: join(root, "scripts", "e2e", "fake-orca.mjs") },
    });
    entry.watch = true;
    return entry;
  };
  relayd = startDaemon();

  const mcp = remote + "/duet/mcp";
  await call(mcp, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "relay-answer-e2e", version: "1" } });
  const tool = async (name, args) => {
    const result = await call(mcp, "tools/call", { name, arguments: args });
    assert.equal(result.isError, false, `${name}: ${result.content?.[0]?.text}`);
    return result.structuredContent;
  };
  const deviceId = await waitFor("the daemon's device", async () => {
    const listed = await tool("list_agents", {});
    return listed.agents.find((agent) => agent.device_id.startsWith("ws:"))?.device_id;
  }, 60_000);
  const declared = await waitFor("answer declared", async () => {
    const names = (await tool("get_device_tools", { device: deviceId })).tools.map((entry) => entry.name);
    return names.includes("answer") ? names : null;
  }, 60_000);
  assert.deepEqual(declared, ["list_items", "get_item", "get_worker", "answer"]);
  // Reads only: retried while the router still routes to a daemon that was just killed.
  const read = (name, args) => waitFor(`${name} to answer`, async () => {
    const result = await call(mcp, "tools/call", { name: "call_device_tool", arguments: { device: deviceId, tool: name, arguments: args } });
    return result.isError ? null : result.structuredContent.result;
  }, 60_000);
  const decisionOf = async (number) => {
    const listed = (await read("list_items", {})).structuredContent;
    const bot = listed.bots.find((entry) => entry.bot.toLowerCase() === BOT.id.toLowerCase());
    return bot?.items?.find((entry) => entry.number === number)?.question?.decision;
  };
  const results = [];
  const pass = (name, detail) => {
    results.push(name);
    console.log(`PASS: ${name}: ${detail}`);
  };

  // 1. An earlier state file: relayd starts, sends nothing again, and finishes the cut-off screen send with its retry key.
  await waitFor("the cut-off send to finish", async () => (await decisionOf(34))?.status === "sent", 60_000);
  for (const number of [30, 31, 32, 33]) assert.equal(sendsFor(number).length, 0, `nothing sent for item ${number}`);
  assert.equal(sendsFor(34).length, 1, "the cut-off send of item 34 was replayed, not sent twice");
  assert.ok(readJson("attempts.json").some((entry) => entry.retry === legacyRetry), "the resumed send used the earlier retry key");
  assert.equal(await decisionOf(30), undefined, "a record waiting on an approval page is gone and its question open");
  assert.equal(await decisionOf(31), undefined, "an expired record is gone and its question open");
  assert.equal((await decisionOf(32))?.status, "sent", "a question sent before stays closed");
  assert.equal((await decisionOf(33))?.status, "unknown", "a send cut off after an approval stays closed as unknown and is not sent");
  pass("earlier state file", "relayd started on a file with pending, expired, sent, sending and cut-off screen records: nothing was sent again, waiting and expired questions reopened, the sending one closed as unknown, and the cut-off screen send was replayed under its earlier retry key (one delivery)");

  // 2. A bot on a paired server that is down reads as not read, and the other bot still reads.
  const listed = (await read("list_items", {})).structuredContent;
  const down = listed.bots.find((entry) => entry.bot.toLowerCase() === DOWN.id.toLowerCase());
  const up = listed.bots.find((entry) => entry.bot.toLowerCase() === BOT.id.toLowerCase());
  assert.equal(down?.ok, false);
  assert.equal(up?.ok, true);
  pass("paired server down", `list_items: the paired bot reads ok:false (${down.error?.code}), the other ok:true; Agent Briefing shows the first as "Not read"`);

  // ------------------------------------------------------------- answers

  const lastLineWant = "The owner chose this answer on Agent Briefing's screen.";
  const lastLine = (body) => body.trimEnd().split(/\r?\n/).at(-1);
  const newKey = () => randomBytes(16).toString("hex");
  const answerArgs = (number, event, label = "Alpha") => ({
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
          device: { name: `relay-answer-e2e-${host}`, platform: "test", version: "0" },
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
  const expectHeld = async (number, label) => {
    const held = await answerCall(briefing, answerArgs(number, `e${number}`, label), newKey());
    assert.equal(held.ok, true, `answer ${number}: ${held.error?.message}`);
    assert.equal(held.structured?.status, "completed");
    assert.equal(held.structured?.results?.length, 1);
    assert.equal(held.structured.results[0].item, number);
    assert.equal(held.structured.results[0].outcome, "failed");
    assert.ok(held.structured.results[0].error?.includes("already has an answer being sent or sent"), held.structured.results[0].error);
    return held;
  };

  // 3. Only Agent Briefing's device may call answer.
  const foreignArgs = answerArgs(1, "e1");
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
  assert.equal(sendsFor(1).length, 0, "a refused caller must send nothing");
  pass("answer foreign callers", "the duet MCP agent and an intruder device declaring briefing got forbidden; nothing was sent");

  // 4. A send, then the same request_id again.
  const key1 = newKey();
  const args1 = answerArgs(1, "e1");
  const first1 = await answerCall(briefing, args1, key1);
  assert.equal(first1.ok, true, `answer 1: ${first1.error?.message}`);
  assert.notEqual(first1.result?.isError, true, `answer 1: ${first1.result?.content?.[0]?.text}`);
  assert.ok(["sending", "completed"].includes(first1.structured?.status), `answer 1 status: ${first1.structured?.status}`);
  const settled1 = await pollAnswer(briefing, args1, key1);
  const result1 = settled1.structured.results.find((entry) => entry.item === 1);
  assert.equal(result1?.outcome, "sent");
  assert.ok(result1.message_id, "a sent result carries message_id");
  const sends1 = sendsFor(1);
  assert.equal(sends1.length, 1, "one send for item 1");
  assert.equal(sends1[0].type, "question");
  assert.equal(lastLine(sends1[0].body), lastLineWant);
  assert.ok(sends1[0].body.includes("The owner answered the question of event e1 on item #1:"));
  const repeat1 = await answerCall(briefing, args1, key1);
  assert.equal(repeat1.ok, true, `repeat answer 1: ${repeat1.error?.message}`);
  assert.notEqual(repeat1.result?.isError, true);
  assert.deepEqual(repeat1.structured, settled1.structured, "a repeat returns the same results");
  assert.equal(sendsFor(1).length, 1, "a repeat sends nothing");
  pass("answer send and repeat", "item 1 sent once with --item, send type question and the screen's last line; the same request_id returned the same result and sent nothing");

  // 5. Another request_id for a question already sent, or closed by the earlier file, is held.
  await expectHeld(1, "Beta");
  await expectHeld(32, "Beta");
  await expectHeld(33, "Beta");
  assert.equal(sendsFor(1).length, 1, "a held card sends nothing");
  assert.equal(sendsFor(32).length + sendsFor(33).length, 0, "a held card sends nothing");
  pass("answer held cards", "a second request_id for item 1 and for items 32 and 33 closed by the earlier file each got a failed card and sent nothing");

  // 6. A batch with one changed event: one stale card, one sent card.
  const item2 = orcaState.items[BOT.name].find((entry) => entry.number === 2);
  item2.lastEventId = "e22";
  item2.question.eventId = "e22";
  writeOrca();
  const key2 = newKey();
  const args2 = {
    decisions: [
      { bot: BOT.id, item: 2, question_event: "e2", answers: [{ ask: 0, choices: ["Alpha"] }] },
      { bot: BOT.id, item: 3, question_event: "e3", answers: [{ ask: 0, choices: ["Beta"] }] },
    ],
  };
  const first2 = await answerCall(briefing, args2, key2);
  assert.equal(first2.ok, true, `answer 2/3: ${first2.error?.message}`);
  assert.notEqual(first2.result?.isError, true, `answer 2/3: ${first2.result?.content?.[0]?.text}`);
  const settled2 = await pollAnswer(briefing, args2, key2);
  const outcome2 = Object.fromEntries(settled2.structured.results.map((entry) => [entry.item, entry.outcome]));
  assert.deepEqual(outcome2, { 2: "stale", 3: "sent" });
  assert.equal(sendsFor(2).length, 0, "the changed event sends nothing");
  assert.equal(sendsFor(3).length, 1, "the good card sends once");
  assert.equal(lastLine(sendsFor(3)[0].body), lastLineWant);
  pass("answer changed event", "one batch with item 2's event changed and item 3 good gave one stale result and one sent; only item 3 was sent");

  // 7. Orca unreadable on a first call: not_sent and no record; the same key sends once later.
  const key4 = newKey();
  setMode({ reads: "fail" });
  const unread4 = await answerCall(briefing, answerArgs(4, "e4"), key4);
  setMode({ reads: "ok" });
  assert.equal(unread4.ok, true, `answer 4: ${unread4.error?.message}`);
  assert.equal(unread4.result?.isError, true, "an unreadable Orca must refuse the call");
  assert.equal(unread4.result?.structuredContent?.error?.code, "not_sent");
  assert.equal(sendsFor(4).length, 0, "nothing sent while Orca could not be read");
  const settled4 = await pollAnswer(briefing, answerArgs(4, "e4"), key4);
  assert.equal(settled4.structured.results.find((entry) => entry.item === 4)?.outcome, "sent");
  assert.equal(sendsFor(4).length, 1, "the same key sent once after Orca came back");
  pass("answer Orca unreadable", "a first call that could not read Orca answered not_sent with nothing sent; the same key then sent item 4 once");

  // 8. Killed mid-send, then restarted: one delivery, one retry key.
  setMode({ send: "slow", slowMs: 8000 });
  const key5 = newKey();
  const args5 = answerArgs(5, "e5");
  const first5 = await answerCall(briefing, args5, key5);
  assert.equal(first5.ok, true, `answer 5: ${first5.error?.message}`);
  assert.notEqual(first5.result?.isError, true);
  await waitFor("the send to start", () => sendsFor(5).length === 1, 30_000);
  const retry5 = sendsFor(5)[0].retry;
  assert.ok(retry5, "the send carries a --retry-request key");
  stop(relayd);
  setMode({ send: "ok" });
  relayd = startDaemon();
  const settled5 = await waitFor("answer 5 to complete after restart", async () => {
    const outcome = await answerCall(briefing, args5, key5);
    return outcome.ok && outcome.structured?.status === "completed" ? outcome : null;
  }, 90_000);
  const sends5 = sendsFor(5);
  assert.equal(sends5.length, 1, "one delivery for item 5 after restart");
  const attempts5 = readJson("attempts.json").filter((entry) => entry.retry === retry5);
  assert.ok(attempts5.length >= 2, `the resumed send tried again (${attempts5.length} attempts)`);
  assert.equal(settled5.structured.results.find((entry) => entry.item === 5)?.outcome, "sent");
  assert.equal(settled5.structured.results.find((entry) => entry.item === 5)?.message_id, sends5[0].messageId);
  assert.equal(lastLine(sends5[0].body), lastLineWant);
  pass("answer restart while sending", `relayd killed mid-send and restarted completed item 5 with one delivery and one retry key (${attempts5.length} attempts)`);

  // 9. A send whose outcome stays unknown after three tries keeps the question closed.
  setMode({ send: "hang" });
  const key6 = newKey();
  const args6 = answerArgs(6, "e6");
  const first6 = await answerCall(briefing, args6, key6);
  assert.equal(first6.ok, true, `answer 6: ${first6.error?.message}`);
  assert.notEqual(first6.result?.isError, true);
  const settled6 = await pollAnswer(briefing, args6, key6, 120_000);
  setMode({ send: "ok" });
  const tries6 = readJson("attempts.json").slice(-3);
  assert.equal(settled6.structured.results.find((entry) => entry.item === 6)?.outcome, "unknown");
  assert.equal(new Set(tries6.map((entry) => entry.retry)).size, 1, "three tries with one retry key");
  assert.equal(sendsFor(6).length, 0);
  await expectHeld(6, "Beta");
  assert.equal(sendsFor(6).length, 0, "answering again sends nothing");
  pass("answer outcome unknown", "three tries with one --retry-request timed out: outcome unknown, and another request_id for the question got a failed card");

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
      assert.equal(entries[0].type, "question");
      assert.equal(lastLine(entries[0].body), lastLineWant);
    }
    pass("agent-briefing send chain", `${sentChain.length} chain item(s) sent once each from the screen path with --item, send type question and the screen's last line`);
  }

  console.log(`ALL ${results.length} PASSED`);
} catch (error) {
  for (const entry of children) console.error(`--- ${entry.label}:\n${entry.output.replaceAll(secret, "<stub-secret>")}`);
  throw error;
} finally {
  for (const entry of children.reverse()) stop(entry);
  rmSync(state, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
}
