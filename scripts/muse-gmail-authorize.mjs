import { createServer } from "node:http";
import { createHash, randomBytes } from "node:crypto";
import { readFile, mkdir, writeFile, stat } from "node:fs/promises";
import { join } from "node:path";
import { spawnSync } from "node:child_process";
import { pathToFileURL } from "node:url";

export const origin = "http://127.0.0.1:48731";
export const redirect = origin + "/oauth/callback";
export const scope = "https://www.googleapis.com/auth/gmail.send";
const google = { authorize: "https://accounts.google.com/o/oauth2/v2/auth", token: "https://oauth2.googleapis.com/token" };

async function tokenRequest(endpoint, params) {
  const response = await fetch(endpoint, { method: "POST", redirect: "error",
    body: new URLSearchParams(params), signal: AbortSignal.timeout(15000) });
  if (!response.ok) throw new Error("Google rejected the token request.");
  const data = await response.json();
  if (typeof data.access_token !== "string" || !data.access_token || data.token_type?.toLowerCase() !== "bearer") {
    throw new Error("Missing bearer access token.");
  }
  return data;
}

export async function authorize(client, openBrowser, endpoints = google, report = () => {}) {
  if (client?.project_id !== "general-451414" || !client.redirect_uris?.includes(redirect) ||
      !client.client_id || !client.client_secret) throw new Error("Check the Web client project and redirect URI.");
  const state = randomBytes(32).toString("base64url");
  const verifier = randomBytes(48).toString("base64url");
  const url = new URL(endpoints.authorize);
  url.search = new URLSearchParams({
    client_id: client.client_id, redirect_uri: redirect, response_type: "code", scope,
    ...(process.env.MUSE_GMAIL_LOGIN_HINT ? { login_hint: process.env.MUSE_GMAIL_LOGIN_HINT } : {}),
    access_type: "offline", prompt: "consent", state,
    code_challenge_method: "S256", code_challenge: createHash("sha256").update(verifier).digest("base64url"),
  });
  const completion = Promise.withResolvers();
  let consumed = false;
  const server = createServer((req, res) => {
    res.setHeader("Cache-Control", "no-store");
    res.setHeader("Referrer-Policy", "no-referrer");
    if (req.method !== "GET" || req.headers.host !== new URL(origin).host) return res.writeHead(400).end();
    const incoming = new URL(req.url, origin);
    if (incoming.pathname !== "/oauth/callback") return res.writeHead(404).end();
    if (incoming.searchParams.get("state") !== state || consumed) {
      report("Callback rejected: session did not match or was already used.");
      return res.writeHead(400).end("Invalid callback.");
    }
    consumed = true;
    const code = incoming.searchParams.get("code");
    report("Matching callback received.");
    res.end("Callback received. Check the terminal for the token and save result.");
    if (!code || incoming.searchParams.has("error")) completion.reject(new Error("Consent declined."));
    else completion.resolve(code);
  });
  // Prevent an early rejection from the callback becoming unhandled while opening the browser.
  completion.promise.catch(() => {});
  const timer = setTimeout(() => completion.reject(new Error("Consent timed out.")), 300000);
  try {
    await new Promise((resolve, reject) => {
      server.once("error", reject);
      server.listen(48731, "127.0.0.1", resolve);
    });
    report("Listening on 127.0.0.1:48731. Waiting up to five minutes for the browser callback.");
    await openBrowser(url.href);
    const fields = { client_id: client.client_id, client_secret: client.client_secret };
    const code = await completion.promise;
    report("Exchanging authorization code.");
    const grant = await tokenRequest(endpoints.token, { ...fields, grant_type: "authorization_code",
      code, redirect_uri: redirect, code_verifier: verifier });
    if (grant.scope !== scope || !grant.refresh_token) throw new Error("Expected an offline Gmail send-only grant.");
    report("Exact send scope and offline token received. Checking refresh.");
    const fresh = await tokenRequest(endpoints.token, { ...fields, grant_type: "refresh_token", refresh_token: grant.refresh_token });
    if (fresh.scope !== undefined && fresh.scope !== scope) throw new Error("Unexpected refreshed scope.");
    report("Refresh verified.");
    return { MUSE_GMAIL_CLIENT_ID: client.client_id, MUSE_GMAIL_CLIENT_SECRET: client.client_secret,
      MUSE_GMAIL_REFRESH_TOKEN: fresh.refresh_token || grant.refresh_token };
  } finally {
    clearTimeout(timer);
    server.close();
    server.closeAllConnections();
  }
}

export async function saveProtected(secrets, directory) {
  const result = spawnSync("powershell.exe", ["-NoProfile", "-NonInteractive", "-Command",
    "$ErrorActionPreference='Stop'; Add-Type -AssemblyName System.Security; $bytes=[Text.Encoding]::UTF8.GetBytes([Console]::In.ReadToEnd()); [Convert]::ToBase64String([Security.Cryptography.ProtectedData]::Protect($bytes,$null,'CurrentUser'))"],
    { input: JSON.stringify(secrets), encoding: "utf8", windowsHide: true });
  if (result.status !== 0 || !/^[A-Za-z0-9+/]+=*$/.test(result.stdout.trim())) throw new Error("Windows credential protection failed.");
  await mkdir(directory, { recursive: true });
  await writeFile(join(directory, "gmail-secrets.dpapi"), result.stdout.trim(), { flag: "wx" });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const file = process.argv[2];
    if (!file || process.platform !== "win32") throw new Error("Expected a Windows Web client JSON file.");
    const directory = join(process.env.LOCALAPPDATA, "AgentRelay", "Muse");
    const existing = await stat(join(directory, "gmail-secrets.dpapi")).catch(error => {
      if (error.code !== "ENOENT") throw error;
    });
    if (existing) throw new Error("Protected bundle already exists.");
    const { web } = JSON.parse(await readFile(file, "utf8"));
    const secrets = await authorize(web, (url) => {
      const proc = spawnSync("powershell.exe", ["-NoProfile", "-NonInteractive", "-Command", "Start-Process $env:RELAY_CONSENT_URL"],
        { env: { ...process.env, RELAY_CONSENT_URL: url }, windowsHide: true, stdio: "ignore" });
      if (proc.status !== 0) throw new Error("Browser could not be opened.");
    }, google, message => console.log(message));
    console.log("Protecting bundle for this Windows user.");
    await saveProtected(secrets, directory);
    console.log("Verified offline Gmail send access. Saved the Windows user-protected deployment secrets.");
  } catch (error) {
    // Allow only our fixed diagnostic strings. Provider messages, request URLs and file contents stay private.
    const safe = ["Consent timed out.", "Consent declined.", "Check the Web client project and redirect URI.",
      "Protected bundle already exists.", "Browser could not be opened.", "Google rejected the token request.",
      "Missing bearer access token.", "Expected an offline Gmail send-only grant.", "Unexpected refreshed scope.",
      "Windows credential protection failed."];
    if (safe.includes(error?.message)) console.error(error.message);
    console.error("Setup failed. Check the Web client file, callback port, consent, scope and existing protected output.");
    process.exitCode = 1;
  }
}
