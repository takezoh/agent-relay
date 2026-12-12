export const MAX_SIZE = 1024 ** 3;
export const DEFAULT_CHUNK = 8 * 1024 ** 2;

export class TransferError extends Error {
  constructor(
    readonly code: string,
    readonly status: number,
    readonly details?: number[],
  ) {
    super(code);
  }
}

function integer(value: unknown, min: number, max: number): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= min && value <= max;
}

export function validateBegin(args: Record<string, unknown>) {
  const { name, size, mime = "application/octet-stream", chunk_size = DEFAULT_CHUNK, sha256 = null } = args;
  if (
    typeof name !== "string" ||
    !name.trim() ||
    name.length > 255 ||
    typeof mime !== "string" ||
    mime.length > 255 ||
    /[\r\n]/.test(mime) ||
    !integer(size, 0, MAX_SIZE) ||
    !integer(chunk_size, 256 * 1024, 64 * 1024 ** 2) ||
    (sha256 !== null && (typeof sha256 !== "string" || !/^[a-f0-9]{64}$/i.test(sha256)))
  ) {
    throw new TransferError("invalid_transfer", 400);
  }
  return { name, size, mime, chunk_size, chunk_count: Math.ceil(size / chunk_size), sha256 };
}

export function chunkLength(t: { size: number; chunk_size: number; chunk_count: number }, i: number) {
  if (!integer(i, 0, t.chunk_count - 1)) throw new TransferError("invalid_chunk_index", 400);
  return Math.min(t.chunk_size, t.size - i * t.chunk_size);
}

export function byteRange(header: string | null, size: number) {
  if (header === null) return { start: 0, end: size - 1 };
  const match = /^bytes=(\d*)-(\d*)$/.exec(header);
  if (!match || (!match[1] && !match[2])) throw new TransferError("invalid_range", 416);
  const start = match[1] ? Number(match[1]) : Math.max(0, size - Number(match[2]));
  const end = match[1] && match[2] ? Math.min(size - 1, Number(match[2])) : size - 1;
  if (!integer(start, 0, size - 1) || !integer(end, start, size - 1))
    throw new TransferError("invalid_range", 416);
  return { start, end };
}

import type { Sender } from "../../contract/agent.js";

export type Grant = { transfer: string; actor: Sender; mode: "upload" | "download"; expiresAt: number };
function encode(data: Uint8Array) {
  return btoa(String.fromCharCode(...data))
    .replaceAll("+", "-")
    .replaceAll("/", "_")
    .replace(/=+$/, "");
}
function decode(data: string) {
  return Uint8Array.from(atob(data.replaceAll("-", "+").replaceAll("_", "/")), (c) => c.charCodeAt(0));
}

export async function signCapability(key: CryptoKey, grant: Grant) {
  const payload = new TextEncoder().encode(JSON.stringify(grant));
  const signature = await crypto.subtle.sign("HMAC", key, payload);
  return "cap_" + encode(payload) + "." + encode(new Uint8Array(signature));
}

export async function verifyCapability(
  key: CryptoKey,
  header: string | null,
  transfer: string,
  mode: Grant["mode"],
  now: number,
) {
  if (!header || !/^Bearer /i.test(header)) throw new TransferError("capability_required", 401);
  const match = /^Bearer cap_([\w-]+)\.([\w-]+)$/i.exec(header);
  if (match && header.length < 4096) {
    try {
      const payload = decode(match[1]!);
      if (await crypto.subtle.verify("HMAC", key, decode(match[2]!), payload)) {
        const grant: Grant = JSON.parse(new TextDecoder().decode(payload));
        if (grant.transfer === transfer && grant.mode === mode) {
          if (grant.expiresAt <= now) throw new TransferError("capability_expired", 403);
          return grant;
        }
      }
    } catch (err) {
      if (err instanceof TransferError) throw err;
    }
  }
  throw new TransferError("capability_invalid", 403);
}
