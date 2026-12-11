import { execFile } from "node:child_process";
import { mkdtemp, readdir, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import assert from "node:assert/strict";
import { test } from "node:test";
import { newRequestId, recordApprovedText } from "./device-approval.mjs";

test("a concurrent run and a process restart reuse one durable local effect", async () => {
  const directory = await mkdtemp(join(tmpdir(), "relay-approval-"));
  try {
    const id = newRequestId();
    const operation = { tool: "demo.record_text", input: "dummy\ninput", approver: "user", expiresAt: Date.now() + 30_000 };
    const entry = new URL("./device-approval.mjs", import.meta.url).href;
    const source = `import { recordApprovedText } from ${JSON.stringify(entry)};
      console.log(await recordApprovedText(${JSON.stringify({ directory, id, operation })}));`;
    const run = () => promisify(execFile)(process.execPath, ["--input-type=module", "-e", source],
      { cwd: fileURLToPath(new URL(".", import.meta.url)) });
    const [first, concurrent] = await Promise.all([run(), run()]);
    const restarted = await run();
    assert.equal(first.stdout, concurrent.stdout);
    assert.equal(first.stdout, restarted.stdout);
    assert.equal(JSON.parse(first.stdout).result, operation.input);
    assert.deepEqual(await readdir(directory), [id + ".json"]);

    await assert.rejects(recordApprovedText({ directory, id, operation: { ...operation, input: "changed" } }), /Conflicting/);
    await assert.rejects(recordApprovedText({ directory, id: newRequestId(), operation: { ...operation, expiresAt: 0 } }), /Execution expired/);
    await assert.rejects(recordApprovedText({ directory, id: newRequestId(Date.now() - 86_400_000), operation }), /expired request ID/);
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});
