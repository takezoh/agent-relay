export async function readBody(request: Request, limit: number): Promise<string | undefined> {
  if (!request.body) return "";
  if (Number(request.headers.get("content-length")) > limit) return;
  const reader = request.body.getReader();
  const bytes = new Uint8Array(limit);
  let used = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes.subarray(0, used));
      if (used + value.length > limit) {
        await reader.cancel();
        return;
      }
      bytes.set(value, used);
      used += value.length;
    }
  } catch {
    return;
  } finally {
    reader.releaseLock();
  }
}
