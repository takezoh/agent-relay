// A stand-in Orca CLI for scripts/relay-decide-e2e.mjs. relayd runs it as its
// Orca binary (through a small shim, since relayd execs one program). It keeps
// its state in FAKE_ORCA_DIR/state.json and its deliveries in
// FAKE_ORCA_DIR/sends.json, so every CLI call is a fresh process as with Orca.
// It answers only what relayd asks for decide: bot list, item list and show,
// orchestration send with --retry-request, --version. The modes in state.json
// make reads fail, make a send hang or take time, and stand for a paired
// server that is down. It never reaches a real Orca.
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";

const dir = process.env.FAKE_ORCA_DIR;
if (!dir) fail("FAKE_ORCA_DIR is not set");
const statePath = join(dir, "state.json");
const sendsPath = join(dir, "sends.json");
const read = (path, fallback) => {
  try {
    return JSON.parse(readFileSync(path, "utf8"));
  } catch {
    return fallback;
  }
};
const state = read(statePath, { bots: [], items: {}, modes: {} });
const args = process.argv.slice(2);
const flag = (name) => {
  const at = args.indexOf(name);
  return at >= 0 ? args[at + 1] : undefined;
};
const print = (result) => process.stdout.write(JSON.stringify({ id: "fake", ok: true, result }) + "\n");
function fail(message, code = "unavailable") {
  process.stdout.write(JSON.stringify({ id: "fake", ok: false, error: { code, message } }) + "\n");
  process.exit(1);
}

const command = args.filter((arg) => !arg.startsWith("--")).slice(0, 3).join(" ");
if (args[0] === "--version") {
  process.stdout.write("1.4.321\n");
} else if (command.startsWith("bot list")) {
  print({ bots: state.bots, unreachable: [] });
} else if (command.startsWith("bot item list")) {
  const bot = flag("--bot");
  if ((state.modes.downBots ?? []).includes(bot)) fail(`server for ${bot} is not reachable`);
  if (state.modes.reads === "fail") fail("orca is not readable");
  const statuses = flag("--status")?.split(",").map((status) => status.replaceAll("-", "_"));
  const items = (state.items[bot] ?? []).filter((item) => !statuses || statuses.includes(item.status));
  print({ botName: bot, items, counts: {}, nextCursor: null });
} else if (command.startsWith("bot item show")) {
  if (state.modes.reads === "fail") fail("orca is not readable");
  const number = Number(args[3]);
  const item = Object.values(state.items).flat().find((entry) => entry.number === number);
  if (!item) fail(`item ${number} not found`, "not_found");
  print({ item, events: [] });
} else if (command.startsWith("orchestration send")) {
  const body = readFileSync(0, "utf8");
  const retry = flag("--retry-request");
  const sends = read(sendsPath, []);
  const attempts = read(join(dir, "attempts.json"), []);
  attempts.push({ retry, at: Date.now() });
  writeFileSync(join(dir, "attempts.json"), JSON.stringify(attempts));
  const replay = sends.find((entry) => retry && entry.retry === retry);
  const mode = state.modes.send ?? "ok";
  // "take-then-hang": Orca stores the message, then the CLI never answers; a
  // retry with the same --retry-request is a replay, as Orca does.
  if (!replay && (mode === "ok" || mode === "slow" || mode === "take-then-hang")) {
    sends.push({ retry, to: flag("--to"), item: Number(flag("--item")), type: flag("--type"), subject: flag("--subject"), body, messageId: `msg_${sends.length + 1}` });
    writeFileSync(sendsPath, JSON.stringify(sends, null, 1));
  }
  if (mode === "hang" || (mode === "take-then-hang" && !replay)) await delay(120_000);
  if (mode === "slow") await delay(Number(state.modes.slowMs ?? 4000));
  if (mode === "refuse") fail("orca refused the send", "invalid_argument");
  const sent = read(sendsPath, []).find((entry) => entry.retry === retry);
  print({ messageId: sent?.messageId ?? replay?.messageId });
} else if (command.startsWith("bot tools")) {
  print({ tools: [] });
} else {
  print({});
}
