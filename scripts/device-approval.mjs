import { randomBytes } from "node:crypto";
import { link, mkdir, open, readFile, unlink } from "node:fs/promises";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

const idPattern = /^(\d{13})-[a-f0-9]{32}$/;
const retention = 86_400_000;

export function newRequestId(now = Date.now()) {
  return `${now}-${randomBytes(16).toString("hex")}`;
}

function checkReplayWindow(id) {
  const match = idPattern.exec(id);
  if (!match || Date.now() >= Number(match[1]) + retention) throw new Error("Invalid or expired request ID");
}

async function readReceipt(file) {
  try {
    return await readFile(file, "utf8");
  } catch (error) {
    if (error.code !== "ENOENT") throw error;
  }
}

// For this tool the one committed receipt is both the effect and its result.
export async function recordApprovedText({ directory, id, operation }) {
  checkReplayWindow(id);
  if (operation.tool !== "demo.record_text" || typeof operation.input !== "string") {
    throw new Error("Unsupported approved operation");
  }
  const file = resolve(directory, id + ".json");
  const receipt = JSON.stringify({ id, operation, result: operation.input });
  const existing = await readReceipt(file);
  if (existing !== undefined) {
    if (existing !== receipt) throw new Error("Conflicting local receipt");
    return existing;
  }
  if (Date.now() >= operation.expiresAt) throw new Error("Execution expired");
  await mkdir(directory, { recursive: true, mode: 0o700 });
  const temporary = `${file}.${randomBytes(16).toString("hex")}.tmp`;
  const handle = await open(temporary, "wx", 0o600);
  try {
    try {
      await handle.writeFile(receipt, "utf8");
      await handle.sync();
    } finally {
      await handle.close();
    }
    if (Date.now() >= operation.expiresAt) throw new Error("Execution expired");
    try {
      await link(temporary, file);
    } catch (error) {
      if (error.code !== "EEXIST" || (await readReceipt(file)) !== receipt) throw error;
    }
    if (process.platform !== "win32") {
      const parent = await open(directory, "r");
      try {
        await parent.sync();
      } finally {
        await parent.close();
      }
    }
    return receipt;
  } finally {
    await unlink(temporary);
  }
}

async function main([command, id, operationPath]) {
  if (command === "new-id") {
    console.log(newRequestId());
    return;
  }
  checkReplayWindow(id);
  const { RELAY_APPROVAL_ORIGIN, CF_ACCESS_CLIENT_ID, CF_ACCESS_CLIENT_SECRET, RELAY_APPROVAL_STATE } = process.env;
  const origin = new URL(RELAY_APPROVAL_ORIGIN);
  if (origin.protocol !== "https:" || origin.origin !== RELAY_APPROVAL_ORIGIN ||
      !CF_ACCESS_CLIENT_ID || !CF_ACCESS_CLIENT_SECRET) throw new Error("Configure the relay HTTPS origin and device token");
  const headers = { "cf-access-client-id": CF_ACCESS_CLIENT_ID, "cf-access-client-secret": CF_ACCESS_CLIENT_SECRET };
  const endpoint = new URL("/device/approvals/" + id, origin);
  async function request(url, options = {}) {
    const response = await fetch(url, { ...options, headers: { ...headers, ...options.headers },
      redirect: "error", signal: AbortSignal.timeout(15_000) });
    if (!response.ok) throw new Error("Relay returned HTTP " + response.status);
    return response;
  }
  if (command === "request" && operationPath) {
    const response = await request(endpoint, { method: "PUT", headers: { "content-type": "application/json" },
      body: await readFile(operationPath, "utf8") });
    console.log((await response.json()).approvalUrl);
    return;
  }
  if (command !== "status" && command !== "run") throw new Error("Use new-id, request ID FILE, status ID or run ID");
  endpoint.pathname += "/result";
  const state = await (await request(endpoint)).json();
  if (command === "status" || state.status === "completed") {
    console.log(JSON.stringify(state));
    return;
  }
  if (!RELAY_APPROVAL_STATE) throw new Error("Configure a private persistent RELAY_APPROVAL_STATE directory");
  const receipt = state.status === "approved"
    ? await recordApprovedText({ directory: RELAY_APPROVAL_STATE, id, operation: state.operation })
    : state.status === "expired" ? await readReceipt(resolve(RELAY_APPROVAL_STATE, id + ".json")) : undefined;
  if (receipt === undefined) {
    console.log(state.status);
    return;
  }
  await request(endpoint, { method: "PUT", headers: { "content-type": "text/plain" }, body: JSON.stringify(JSON.parse(receipt).result) });
  console.log("completed");
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  main(process.argv.slice(2)).catch(error => {
    console.error(error.message);
    process.exitCode = 1;
  });
}
