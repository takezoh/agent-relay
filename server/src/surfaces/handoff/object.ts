import { DurableObject } from "cloudflare:workers";
import { constantTimeEqual } from "../../shared/identity.js";
import { CAPABILITY, digest, parseBatch } from "./batch.js";

interface AllocationBase {
  owner: string;
  expiresAt: number;
  capabilityHash: string;
}

export type OwnerAllocation = AllocationBase & { reader: "owner"; recipient?: never };
type Allocation = OwnerAllocation | (AllocationBase & { reader?: never; recipient: string });

const CLEANUP_INTERVAL = 60_000;
const LATE_WRITE_WINDOW = 60 * CLEANUP_INTERVAL;
const ALLOCATION = "allocation";
const CLEANUP = "cleanup";

export class Handoff extends DurableObject<Env> {
  private uploads = 0;

  override async fetch(request: Request): Promise<Response> {
    try {
      return await this.serve(request);
    } catch {
      return new Response(null, { status: 503 });
    }
  }

  private async serve(request: Request): Promise<Response> {
    const bucket = this.env.HANDOFF_BUCKET;
    if (!bucket) return new Response(null, { status: 503 });

    const route = new URL(request.url).pathname;
    if (route === "/allocate" && request.method === "POST") {
      // Only the authenticated MCP adapter has this binding and builds this request.
      const allocation = await request.json<OwnerAllocation>();
      const created = await this.ctx.storage.transaction(async tx => {
        if (await tx.get(ALLOCATION) || await tx.get(CLEANUP)) return false;
        await tx.put(ALLOCATION, allocation);
        await tx.setAlarm(allocation.expiresAt);
        return true;
      });
      return new Response(null, { status: created ? 201 : 409 });
    }

    const allocation = await this.ctx.storage.get<Allocation>(ALLOCATION);
    if (!allocation) return new Response(null, { status: 404 });
    const objectKey = this.ctx.id.toString();
    if (route === "/status" && request.method === "GET") {
      if (request.headers.get("x-handoff-owner") !== allocation.owner) return new Response(null, { status: 404 });
      if (Date.now() >= allocation.expiresAt) return Response.json({ state: "expired" });
      const object = await bucket.head(objectKey);
      const state = Date.now() >= allocation.expiresAt ? "expired" : object ? "submitted" : "pending";
      return Response.json({ state });
    }
    if ((route === "/read" || route === "/authorize-reader") && request.method === "GET") {
      const subject = request.headers.get("x-handoff-recipient");
      const allowed = subject && (allocation.recipient !== undefined
        ? subject === allocation.recipient
        : allocation.reader === "owner");
      if (!allowed) return new Response(null, { status: 403 });
      if (Date.now() >= allocation.expiresAt) return new Response(null, { status: 410 });
      if (route === "/authorize-reader") return new Response(null, { status: 204 });
      const object = await bucket.get(objectKey);
      if (Date.now() >= allocation.expiresAt) {
        await object?.body.cancel();
        return new Response(null, { status: 410 });
      }
      return object ? new Response(object.body, { headers: { "content-type": "application/json" } })
        : new Response(null, { status: 404 });
    }
    if (route !== "/submit" || request.method !== "POST") return new Response(null, { status: 405 });
    const capability = request.headers.get("x-handoff-write-token") ?? "";
    if (!CAPABILITY.test(capability) || !constantTimeEqual(await digest(capability), allocation.capabilityHash)) {
      return new Response(null, { status: 403 });
    }
    if (Date.now() >= allocation.expiresAt) return new Response(null, { status: 410 });
    if (this.uploads >= 4) return new Response(null, { status: 429 });
    this.uploads += 1;
    try {
      const batch = await parseBatch(request);
      if (!batch.ok) return new Response(null, { status: batch.status });
      // The bounded batch is one immutable object. R2 can publish it entirely
      // with one conditional write, including when callers race or retry.
      const body = JSON.stringify(batch.entries);
      const fingerprint = await digest(body);
      if (Date.now() >= allocation.expiresAt) return new Response(null, { status: 410 });
      const stored = await bucket.put(objectKey, body, {
        onlyIf: { etagDoesNotMatch: "*" },
        customMetadata: { fingerprint },
      });
      if (Date.now() >= allocation.expiresAt) {
        await bucket.delete(objectKey);
        return new Response(null, { status: 410 });
      }
      if (stored) return new Response(null, { status: 201 });
      const existing = await bucket.head(objectKey);
      if (Date.now() >= allocation.expiresAt) return new Response(null, { status: 410 });
      return new Response(null, { status: !existing ? 503 : existing.customMetadata?.fingerprint === fingerprint ? 200 : 409 });
    } finally {
      this.uploads -= 1;
    }
  }

  override async alarm(): Promise<void> {
    const storage = this.ctx.storage;
    const allocation = await storage.get<Allocation>(ALLOCATION);
    const expiresAt = allocation?.expiresAt ?? await storage.get<number>(CLEANUP);
    if (expiresAt === undefined) return;
    if (Date.now() < expiresAt) {
      await storage.setAlarm(expiresAt);
      return;
    }
    const bucket = this.env.HANDOFF_BUCKET;
    if (!bucket) throw new Error("Handoff storage unavailable");
    try {
      await bucket.delete(this.ctx.id.toString());
    } catch {
      await storage.setAlarm(Date.now() + CLEANUP_INTERVAL);
      return;
    }
    await storage.transaction(async tx => {
      await tx.delete(ALLOCATION);
      // Keep sweeping a deterministic key even if an in-flight PUT could
      // finish after the first deletion. Lifecycle picks up later remnants.
      if (Date.now() < expiresAt + LATE_WRITE_WINDOW || this.uploads > 0) {
        await tx.put(CLEANUP, expiresAt);
        await tx.setAlarm(Date.now() + CLEANUP_INTERVAL);
      } else {
        await tx.delete(CLEANUP);
      }
    });
  }
}
