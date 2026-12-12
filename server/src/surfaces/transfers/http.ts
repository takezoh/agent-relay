import { byteRange, TransferError } from "../../router/domain/transfers.js";
import { ROUTER_NAME } from "../../router/client.js";

type ReadPlan = { size: number; chunk_size: number; keys: string[]; sha256: string | null };

export async function transferHttp(
  request: Request,
  env: RelayEnv,
  ctx: ExecutionContext,
  id: string,
  index?: string,
) {
  const upload = request.method === "PUT";
  if ((!upload && request.method !== "GET") || (upload && index === undefined))
    return new Response(null, { status: 405 });
  const router = env.RELAY_ROUTER.get(env.RELAY_ROUTER.idFromName(ROUTER_NAME));
  const headers = new Headers({ "x-direction": upload ? "upload" : "download" });
  // A downloader that only speaks HTTP asks for the chunk manifest instead of bytes.
  const manifest = !upload && index === undefined &&
    new Headers(request.headers).get("accept")?.includes("application/json") === true;
  if (manifest) headers.set("x-manifest", "1");
  const auth = request.headers.get("Authorization");
  if (auth) headers.set("Authorization", auth);
  const plan = await router.fetch(request.url, { headers });
  if (!plan.ok) return plan;
  if (manifest) {
    return new Response(plan.body, {
      status: 200,
      headers: { "content-type": "application/json", "cache-control": "no-store" },
    });
  }
  if (upload) {
    const { size } = await plan.json<{ size: number }>();
    const length = request.headers.get("Content-Length");
    if ((length !== null && Number(length) !== size) || !request.body)
      return failure("chunk_size_mismatch", 400);
    const digest = request.headers.get("x-relay-sha256");
    if (digest !== null && !/^[a-f0-9]{64}$/i.test(digest)) return failure("invalid_checksum", 400);
    const key = "transfers/" + id + "/" + index + "/" + crypto.randomUUID();
    const stream = new FixedLengthStream(size);
    const digester = new crypto.DigestStream("SHA-256");
    const writer = stream.writable.getWriter();
    const hashWriter = digester.getWriter();
    let received = 0;
    let storageWrite: Promise<R2Object | null> | undefined;
    const write = request.body
      .pipeTo(
        new WritableStream<Uint8Array>({
          async write(chunk) {
            const remaining = size - received;
            const valid = chunk.subarray(0, remaining);
            if (valid.length) {
              storageWrite ??= env.RELAY_BLOBS.put(
                key,
                stream.readable,
                digest ? { sha256: digest } : {},
              ).catch(async () => {
                await writer.abort("storage rejected the chunk").catch(() => {});
                return null;
              });
              await hashWriter.write(valid);
              await writer.write(valid);
              received += valid.length;
              if (received === size) await writer.close();
            }
            if (chunk.length > remaining) {
              throw new TransferError("chunk_size_mismatch", 400);
            }
          },
        }),
      )
      .finally(async () => {
        await hashWriter.close();
        if (storageWrite && received < size) await writer.abort("incomplete chunk");
      });
    const complete = await write.then(
      () => received === size,
      () => false,
    );
    const stored = await storageWrite;
    if (!complete) {
      if (stored) await env.RELAY_BLOBS.delete(key);
      return failure("chunk_size_mismatch", 400);
    }
    if (!stored) return failure("chunk_rejected", 400);
    const hash = Array.from(new Uint8Array(await digester.digest), (b) =>
      b.toString(16).padStart(2, "0"),
    ).join("");
    headers.set("x-chunk-hash", hash);
    headers.set("x-object-key", key);
    const receipt = await router.fetch(request.url, { headers });
    if (!receipt.ok) ctx.waitUntil(env.RELAY_BLOBS.delete(key));
    return receipt;
  }
  const file = await plan.json<ReadPlan>();
  const range = request.headers.get("Range");
  let span;
  try {
    span = byteRange(range, file.size);
  } catch (e) {
    if (e instanceof TransferError)
      return failure(e.code, e.status, { "Content-Range": "bytes */" + file.size });
    throw e;
  }
  const { start, end } = span;
  const responseHeaders = new Headers({
    "Content-Type": "application/octet-stream",
    "Content-Length": String(end - start + 1),
    "Accept-Ranges": "bytes",
    "Cache-Control": "no-store",
  });
  if (file.sha256) responseHeaders.set("x-relay-sha256", file.sha256);
  if (range) responseHeaders.set("Content-Range", "bytes " + start + "-" + end + "/" + file.size);
  const output = new FixedLengthStream(end - start + 1);
  const pipe = async () => {
    for (let pos = start; pos <= end; ) {
      const offset = pos % file.chunk_size,
        length = Math.min(file.chunk_size - offset, end - pos + 1);
      const object = await env.RELAY_BLOBS.get(file.keys[Math.floor(pos / file.chunk_size)]!, {
        range: { offset, length },
      });
      if (!object) throw new Error("chunk_not_ready");
      await object.body.pipeTo(output.writable, { preventClose: true });
      pos += length;
    }
    await output.writable.close();
  };
  ctx.waitUntil(pipe().catch((e) => output.writable.abort(e)));
  return new Response(output.readable, { status: range ? 206 : 200, headers: responseHeaders });
}
function failure(code: string, status: number, headers?: Record<string, string>) {
  return Response.json({ error: { code } }, { status, headers });
}
