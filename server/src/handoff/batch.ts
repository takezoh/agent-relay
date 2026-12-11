export const MAX_BODY = 1024 * 1024;
const MAX_ENTRIES = 32;
const MAX_KEY_LENGTH = 128;
export const ID = /^[a-f0-9]{32}$/;
export const CAPABILITY = /^[a-f0-9]{64}$/;
export const SUBJECT = /^[A-Za-z0-9._:@|-]{1,200}$/;

interface Entry {
  key: string;
  type: "text" | "binary";
  value: string;
}

type Batch = { ok: true; entries: Entry[] } | { ok: false; status: number };

export async function parseBatch(request: Request): Promise<Batch> {
  if (!request.body || !/^application\/json(?:\s*;|$)/i.test(request.headers.get("content-type") ?? "")) {
    return { ok: false, status: 415 };
  }
  if (Number(request.headers.get("content-length")) > MAX_BODY) return { ok: false, status: 413 };
  const reader = request.body.getReader();
  const bytes = new Uint8Array(MAX_BODY);
  let size = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      if (size + value.length > MAX_BODY) {
        await reader.cancel();
        return { ok: false, status: 413 };
      }
      bytes.set(value, size);
      size += value.length;
    }
    const raw: unknown = JSON.parse(new TextDecoder("utf-8", { fatal: true, ignoreBOM: false }).decode(bytes.subarray(0, size)));
    if (!Array.isArray(raw) || raw.length < 1 || raw.length > MAX_ENTRIES) return { ok: false, status: 400 };
    const entries: Entry[] = [];
    const keys = new Set<string>();
    for (const item of raw) {
      if (item === null || typeof item !== "object") return { ok: false, status: 400 };
      const { key, type, value } = item;
      if (typeof key !== "string" || !key.length || key.length > MAX_KEY_LENGTH || keys.has(key) ||
          (type !== "text" && type !== "binary") || typeof value !== "string") return { ok: false, status: 400 };
      // Require canonical Base64 so alternate encodings cannot change retry identity.
      if (type === "binary" && btoa(atob(value)) !== value) return { ok: false, status: 400 };
      keys.add(key);
      entries.push({ key, type, value });
    }
    entries.sort((a, b) => a.key < b.key ? -1 : a.key > b.key ? 1 : 0);
    return { ok: true, entries };
  } catch {
    return { ok: false, status: 400 };
  } finally {
    reader.releaseLock();
  }
}

export async function digest(value: string): Promise<string> {
  return hex(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(value))));
}

export function randomHex(bytes: number): string {
  return hex(crypto.getRandomValues(new Uint8Array(bytes)));
}

function hex(bytes: Uint8Array): string {
  return Array.from(bytes, byte => byte.toString(16).padStart(2, "0")).join("");
}
