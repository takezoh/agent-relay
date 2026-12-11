// Run from server with npm run test:curl. All services bind to loopback.
import { unstable_dev } from "wrangler";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { mkdtemp, readFile, writeFile, unlink, rmdir } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import assert from "node:assert/strict";
const port = Number(process.env.RELAY_TEST_PORT ?? 19087);
const origin = "http://127.0.0.1:" + port,
  tmp = await mkdtemp(join(tmpdir(), "relay-curl-"));
const dev = await unstable_dev("src/index.ts", {
  config: "wrangler.toml",
  ip: "127.0.0.1",
  port,
  local: true,
  persist: false,
  vars: {
    DEVICE_AUTH: "stub",
    DEVICE_AUTH_STUB_CLIENT_ID: "curl-test",
    DEVICE_AUTH_STUB_CLIENT_SECRET: "local",
    RELAY_PUBLIC_ORIGIN: origin,
  },
  experimental: { disableExperimentalWarning: true },
});
try {
  const call = async (name, args) => {
    const response = await fetch(origin + "/mcp/acceptance", {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "cf-access-client-id": "curl-test",
        "cf-access-client-secret": "local",
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: { name, arguments: args },
      }),
    });
    const res = await response.json();
    assert.equal(res.result?.isError, false);
    return res.result.structuredContent;
  };
  const curl = (args) =>
    promisify(execFile)(process.platform === "win32" ? "curl.exe" : "curl", ["-sS", ...args]).catch((e) => {
      throw Error(e.stderr);
    });
  const chunks = Array.from({ length: 3 }, (_, i) => Buffer.alloc(8 * 1024 * 1024, i + 1));
  const begin = await call("begin_transfer", {
    name: "parallel.bin",
    size: chunks.length * chunks[0].length,
  });
  const results = await Promise.all(
    chunks.map(async (data, i) => {
      const path = join(tmp, String(i));
      await writeFile(path, data);
      return JSON.parse(
        (
          await curl([
            "-T",
            path,
            "-H",
            "Authorization: Bearer " + begin.upload.capability,
            begin.upload.url.replace("{index}", i),
          ])
        ).stdout,
      );
    }),
  );
  assert.ok(results.every((r) => r.size === chunks[0].length));
  const id = { transfer_id: begin.transfer_id };
  await call("complete_transfer", id);
  const { download } = await call("transfer_status", id);
  const out = join(tmp, "download.bin");
  await writeFile(out, chunks[0].subarray(0, 9001));
  await curl(["-C", "-", "-o", out, "-H", "Authorization: Bearer " + download.capability, download.file_url]);
  assert.ok((await readFile(out)).equals(Buffer.concat(chunks)));
  console.log("PASS parallel 8 MiB chunks and curl resume.");
} finally {
  await dev.stop();
  for (const file of ["0", "1", "2", "download.bin"])
    await unlink(join(tmp, file)).catch((error) => {
      if (error.code !== "ENOENT") throw error;
    });
  await rmdir(tmp);
}
