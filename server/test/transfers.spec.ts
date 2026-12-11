import { env, reset, runInDurableObject, runDurableObjectAlarm } from "cloudflare:test";
import { it, expect, beforeEach } from "vitest";
import {
  connectDevice,
  sayHello,
  BOT_DEVELOPER as owner,
  BOT_REVIEWER as recipient,
  okResult,
  errorCode,
  deviceIdFor,
  fetchAs,
  routerStub,
} from "./helpers.js";

beforeEach(async () => {
  await reset();
});
type Descriptor = { url: string; file_url: string; capability: string };
const size = 256 * 1024;
async function request(d: Descriptor, i: number | null, init: RequestInit = {}) {
  const path = new URL(i === null ? d.file_url : d.url.replace("{index}", String(i))).pathname;
  const response = await fetchAs(
    path,
    { ...init, headers: { Authorization: "Bearer " + d.capability, ...init.headers } },
    {},
  );
  return new Response(await response.arrayBuffer(), response);
}
it("sends an uploading transfer, resumes it, streams parallel chunks and removes acknowledged bytes", async () => {
  const device = await connectDevice();
  try {
    await sayHello(device);
    const begin = okResult(
      await device.call(owner, "begin_transfer", { name: "file.bin", size: size * 2 + 1, chunk_size: size }),
    );
    const id = { transfer_id: begin.transfer_id };
    const upload = begin.upload as Descriptor;
    const send = okResult(
      await device.call(owner, "send_message", {
        to: deviceIdFor() + "/" + recipient,
        body: "file",
        attachments: [begin.transfer_id],
      }),
    );
    const message_id = (send.message as { message_id: string }).message_id;
    const bytes = new Uint8Array(size).fill(23);
    const invalid = await request(upload, 0, {
      method: "PUT",
      body: bytes,
      headers: { "x-relay-sha256": "0".repeat(64) },
    });
    expect(invalid.status).toBe(400);
    expect(
      (await Promise.all([0, 1].map((i) => request(upload, i, { method: "PUT", body: bytes })))).map(
        (r) => r.status,
      ),
    ).toEqual([201, 201]);
    const early = okResult(await device.call(recipient, "transfer_status", id));
    expect(early.chunks_done).toEqual([0, 1]);
    const download = early.download as Descriptor;
    expect((await request(download, 2)).status).toBe(409);
    const parts = await Promise.all(
      [0, 1].map(async (i) => new Uint8Array(await (await request(download, i)).arrayBuffer())),
    );
    expect(parts.every((p) => p.length === size && p[0] === 23)).toBe(true);
    expect(errorCode(await device.call(owner, "complete_transfer", id))).toBe("missing_chunks");
    const resumed = okResult(await device.call(owner, "transfer_status", id));
    expect(
      (await request(resumed.upload as Descriptor, 2, { method: "PUT", body: new Uint8Array([42]) })).status,
    ).toBe(201);
    okResult(await device.call(owner, "complete_transfer", id));
    const range = await request(download, null, { headers: { range: "bytes=" + (2 * size - 2) + "-" } });
    expect(range.status).toBe(206);
    expect([...new Uint8Array(await range.arrayBuffer())]).toEqual([23, 23, 42]);
    const get = okResult(await device.call(recipient, "get_message", { message_id }));
    expect(get.message).toMatchObject({ attachments: [{ state: "complete", transfer_id: id.transfer_id }] });
    okResult(await device.call(recipient, "acknowledge", { message_id }));
    expect((await request(download, 0)).status).toBe(410);
    await runDurableObjectAlarm(routerStub());
    expect((await env.RELAY_BLOBS.list()).objects).toHaveLength(0);
  } finally {
    device.close();
    await device.closed;
  }
});
it.each(["abort", "expire"])("cleans orphaned chunks on %s", async (reason) => {
  const device = await connectDevice();
  try {
    await sayHello(device);
    const begin = okResult(await device.call(owner, "begin_transfer", { name: "one", size: 1 }));
    expect((await request(begin.upload as Descriptor, 0, { method: "PUT", body: "x" })).status).toBe(201);
    if (reason === "abort")
      okResult(await device.call(owner, "abort_transfer", { transfer_id: begin.transfer_id }));
    else
      await runInDurableObject(routerStub(), (_, ctx) => {
        ctx.storage.sql.exec("UPDATE transfers SET expires=0,deadline=0");
      });
    await runDurableObjectAlarm(routerStub());
    expect((await env.RELAY_BLOBS.list()).objects).toHaveLength(0);
  } finally {
    device.close();
    await device.closed;
  }
});

it("restricts upload and resume to the relevant Agents and keeps attachment idempotency", async () => {
  const device = await connectDevice();
  try {
    await sayHello(device);
    const begin = okResult(await device.call(owner, "begin_transfer", { name: "file", size: 1 }));
    const id = { transfer_id: begin.transfer_id },
      upload = begin.upload as Descriptor;
    expect(errorCode(await device.call(recipient, "transfer_status", id))).toBe("forbidden");
    expect((await request(upload, 0)).status).toBe(403);
    const path = new URL(upload.url.replace("{index}", "0")).pathname;
    const anonymous = await fetchAs(path, { method: "PUT", body: "x" }, {});
    expect(anonymous.status).toBe(401);
    expect(await anonymous.json()).toMatchObject({ error: { code: "capability_required" } });
    expect((await request(upload, 1, { method: "PUT", body: "x" })).status).toBe(400);
    expect((await request(upload, 0, { method: "PUT", body: "xx" })).status).toBe(400);
    expect((await request(upload, 0, { method: "PUT", body: "" })).status).toBe(400);
    const args = {
      to: deviceIdFor() + "/" + recipient,
      body: "file",
      idempotency_key: "send",
      attachments: [begin.transfer_id],
    };
    okResult(await device.call(owner, "send_message", args));
    expect(okResult(await device.call(owner, "send_message", args)).idempotent_replay).toBe(true);
    expect(errorCode(await device.call(owner, "send_message", { ...args, attachments: [] }))).toBe(
      "idempotency_conflict",
    );
    const pending = device.call(recipient, "transfer_status", { ...id, wait_seconds: 2 });
    await Promise.all(["a", "b"].map((body) => request(upload, 0, { method: "PUT", body })));
    expect(okResult(await pending).chunks_done).toEqual([0]);
    okResult(await device.call(owner, "complete_transfer", id));
    const final = okResult(await device.call(recipient, "transfer_status", id)),
      download = final.download as Descriptor;
    const response = await request(download, 0);
    const hash = Array.from(
      new Uint8Array(await crypto.subtle.digest("SHA-256", await response.arrayBuffer())),
      (b) => b.toString(16).padStart(2, "0"),
    ).join("");
    expect(response.headers.get("x-relay-sha256")).toBe(hash);
    expect(final.chunk_sha256).toMatchObject({ "0": hash });
    expect(okResult(await device.call(recipient, "list_messages", {})).messages).toMatchObject([
      { attachments: [{ state: "complete" }] },
    ]);
    await runInDurableObject(routerStub(), (_, ctx) => {
      ctx.storage.sql.exec("UPDATE transfers SET expires=0");
    });
    expect((await request(download, 0)).status).toBe(410);
    await runDurableObjectAlarm(routerStub());
    expect((await env.RELAY_BLOBS.list()).objects).toHaveLength(0);
  } finally {
    device.close();
    await device.closed;
  }
});
