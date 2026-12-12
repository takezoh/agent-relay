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
  type Frame,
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
    const finished = okResult(await device.call(recipient, "transfer_status", id)).download as Descriptor;
    const range = await request(finished, null, { headers: { range: "bytes=" + (2 * size - 2) + "-" } });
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

it("lists a message's attachments, offers chunks before completion, and answers an HTTP manifest", async () => {
  const device = await connectDevice();
  try {
    await sayHello(device);
    const begin = okResult(
      await device.call(owner, "begin_transfer", { name: "doc.bin", size: size * 2, chunk_size: size }),
    );
    const id = { transfer_id: begin.transfer_id };
    const upload = begin.upload as Descriptor;
    const send = okResult(
      await device.call(owner, "send_message", {
        to: deviceIdFor() + "/" + recipient,
        body: "doc",
        attachments: [begin.transfer_id],
      }),
    );
    const message = (send.message as { message_id: string }).message_id;

    expect((await request(upload, 0, { method: "PUT", body: new Uint8Array(size) })).status).toBe(201);

    // One transfer: the present and missing indexes, and a chunk template only.
    const early = okResult(await device.call(recipient, "transfer_status", id));
    expect(early).toMatchObject({ state: "uploading", chunks_present: [0], chunks_missing: [1] });
    const earlyDownload = early.download as Record<string, unknown>;
    expect(earlyDownload).toMatchObject({ complete: false });
    expect(earlyDownload).not.toHaveProperty("file_url");

    // The message form lists the same attachment from the message side.
    const listed = okResult(await device.call(recipient, "list_attachments", { message_id: message }));
    const attachments = listed.attachments as Array<Record<string, unknown>>;
    expect(attachments).toMatchObject([
      {
        transfer_id: begin.transfer_id,
        state: "uploading",
        chunk_size: size,
        chunk_count: 2,
        chunks_present_count: 1,
      },
    ]);
    expect(attachments[0]!.download).not.toHaveProperty("file_url");
    // The older name still answers for a client that has not moved yet.
    expect(okResult(await device.call(recipient, "transfer_status", { message_id: message })).attachments).toMatchObject([
      { transfer_id: begin.transfer_id },
    ]);

    // A downloader that speaks only HTTP reads availability instead of bytes.
    const path = "/cap/transfers/" + begin.transfer_id;
    const manifest = await fetchAs(
      path,
      {
        headers: {
          Authorization: "Bearer " + String(earlyDownload.capability),
          accept: "application/json",
        },
      },
      {},
    );
    expect(manifest.status).toBe(200);
    expect(await manifest.json()).toMatchObject({
      state: "uploading",
      chunk_size: size,
      chunk_count: 2,
      chunks_present: [0],
    });
    expect((await fetchAs(path, { headers: { accept: "application/json" } }, {})).status).toBe(401);

    expect((await request(upload, 1, { method: "PUT", body: new Uint8Array(size) })).status).toBe(201);
    okResult(await device.call(owner, "complete_transfer", id));
    const final = okResult(await device.call(recipient, "list_attachments", { message_id: message }));
    const attachment = (final.attachments as Array<{ download: Record<string, unknown> }>)[0]!;
    expect(attachment.download).toMatchObject({ complete: true });
    expect(attachment.download).toHaveProperty("file_url");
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

it("lets the device itself attach a file, and the recipient download it", async () => {
  const device = await connectDevice();
  try {
    await sayHello(device);
    // The device uploads as itself: a transfer owned by the device, not by an Agent.
    const begin = okResult(
      await device.callAsDevice("begin_transfer", { name: "backup.bin", size: 1024, chunk_size: 256 * 1024 }),
    );
    const upload = begin.upload as Descriptor;
    expect((await request(upload, 0, { method: "PUT", body: new Uint8Array(1024).fill(7) })).status).toBe(201);
    okResult(await device.callAsDevice("complete_transfer", { transfer_id: begin.transfer_id }));

    const sent = okResult(
      await device.callAsDevice("send_message", {
        to: deviceIdFor() + "/" + recipient,
        body: "the nightly backup",
        attachments: [begin.transfer_id],
      }),
    );
    const message = sent.message as { message_id: string; from: Frame; attachments: Frame[] };
    expect(message.from).toEqual({ kind: "device", device_id: deviceIdFor() });
    expect(message.attachments).toMatchObject([{ state: "complete" }]);

    // The recipient Agent downloads it like any attachment.
    const listed = okResult(await device.call(recipient, "list_attachments", { message_id: message.message_id }));
    const download = (listed.attachments as { download: Descriptor }[])[0]!.download;
    const file = await request(download, 0);
    expect(file.status).toBe(200);
    expect((await file.arrayBuffer()).byteLength).toBe(1024);

    // An Agent cannot pass off a device's transfer as its own.
    expect(
      errorCode(
        await device.call(owner, "send_message", {
          to: deviceIdFor() + "/" + recipient,
          body: "not mine",
          attachments: [begin.transfer_id],
        }),
      ),
    ).toBe("attachment_unavailable");
    // And the device still cannot read a box.
    expect(errorCode(await device.callAsDevice("list_messages"))).toBe("agent_only");
  } finally {
    device.close();
    await device.closed;
  }
});
