import test from "node:test";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { createHash } from "node:crypto";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { spawnSync } from "node:child_process";
import { authorize, redirect, scope, saveProtected } from "./muse-gmail-authorize.mjs";

const client = { project_id: "general-451414", client_id: "fake-id", client_secret: "fake-secret", redirect_uris: [redirect] };
for (const scenario of ["success", "extra scope", "missing refresh", "refresh rejected", "refreshed scope changed"]) {
  test(scenario, async () => {
    let challenge;
    const calls = [];
    const fake = createServer(async (req, res) => {
      if (req.url.startsWith("/authorize?")) {
        const args = new URL(req.url, "http://localhost").searchParams;
        assert.equal(args.get("scope"), scope);
        assert.equal(args.get("access_type"), "offline");
        assert.equal(args.get("prompt"), "consent");
        assert.equal(args.get("code_challenge_method"), "S256");
        assert.equal(args.get("redirect_uri"), redirect);
        challenge = args.get("code_challenge");
        assert.equal((await fetch(redirect + "?state=wrong&code=bad")).status, 400);
        res.writeHead(302, { location: redirect + "?code=fake-code&state=" + args.get("state") }).end();
        return;
      }
      assert.equal(req.url, "/token");
      assert.equal(req.method, "POST");
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const data = new URLSearchParams(Buffer.concat(chunks).toString());
      assert.equal(data.get("client_secret"), client.client_secret);
      assert.equal(data.get("client_id"), client.client_id);
      calls.push(data.get("grant_type"));
      if (data.get("grant_type") === "authorization_code") {
        assert.equal(data.get("code"), "fake-code");
        assert.equal(data.get("redirect_uri"), redirect);
        assert.equal(createHash("sha256").update(data.get("code_verifier")).digest("base64url"), challenge);
        res.end(JSON.stringify({ scope: scenario === "extra scope" ? scope + " email" : scope,
          refresh_token: scenario === "missing refresh" ? null : "fake-refresh", access_token: "fake-access", token_type: "Bearer" }));
      } else {
        assert.equal(data.get("refresh_token"), "fake-refresh");
        if (scenario === "refresh rejected") return res.writeHead(400).end();
        res.end(JSON.stringify({ scope: scenario === "refreshed scope changed" ? "email" : scope, access_token: "new", token_type: "Bearer" }));
      }
    });
    await new Promise(resolve => fake.listen(0, "127.0.0.1", resolve));
    const endpoint = "http://127.0.0.1:" + fake.address().port;
    try {
      const progress = [];
      const run = authorize(client, async url => assert.equal((await fetch(url)).status, 200),
        { authorize: endpoint + "/authorize", token: endpoint + "/token" }, event => progress.push(event));
      if (scenario === "success") {
        assert.deepEqual(await run, { MUSE_GMAIL_CLIENT_ID: "fake-id", MUSE_GMAIL_CLIENT_SECRET: "fake-secret",
          MUSE_GMAIL_REFRESH_TOKEN: "fake-refresh" });
      } else await assert.rejects(run);
      assert.ok(progress.includes("Callback rejected: session did not match or was already used."));
      assert.ok(progress.includes("Matching callback received."));
      assert.equal(progress.includes("Refresh verified."), scenario === "success");
      assert.doesNotMatch(progress.join("\n"), /fake-|[?&](code|state)=/);
      assert.deepEqual(calls, ["extra scope", "missing refresh"].includes(scenario) ?
        ["authorization_code"] : ["authorization_code", "refresh_token"]);
    } finally {
      fake.close();
      fake.closeAllConnections();
    }
  });
}

test("Windows protects the secret bundle for the same user and prevents overwrites", { skip: process.platform !== "win32" }, async () => {
  const dir = await mkdtemp(join(tmpdir(), "relay-gmail-fake-"));
  try {
    const values = { MUSE_GMAIL_REFRESH_TOKEN: "fake-refresh" };
    await saveProtected(values, dir);
    await assert.rejects(saveProtected(values, dir), { code: "EEXIST" });
    const ciphertext = await readFile(join(dir, "gmail-secrets.dpapi"), "utf8");
    assert.ok(!ciphertext.includes("fake-refresh"));
    const result = spawnSync("powershell.exe", ["-NoProfile", "-NonInteractive", "-Command",
      "$ErrorActionPreference='Stop'; Add-Type -AssemblyName System.Security; $bytes=[Convert]::FromBase64String([Console]::In.ReadToEnd()); [Text.Encoding]::UTF8.GetString([Security.Cryptography.ProtectedData]::Unprotect($bytes,$null,'CurrentUser'))"],
      { input: ciphertext, encoding: "utf8", windowsHide: true });
    assert.equal(result.status, 0);
    assert.deepEqual(JSON.parse(result.stdout), values);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});
