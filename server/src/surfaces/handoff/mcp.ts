import type { OpResult } from "../../router/app/ops.js";
import type { HandoffOp } from "../../contract/frames.js";
import { digest, ID, randomHex } from "./batch.js";
import { SUBJECT } from "../../shared/identity.js";
import { handoffStub, type HandoffConfig } from "./http.js";
import type { OwnerAllocation } from "./object.js";

export const MCP_SUBJECT_HEADER = "x-relay-mcp-subject";
const MAX_TTL_SECONDS = 7 * 24 * 60 * 60;
export type HandoffCaller =
  | { kind: "remote"; subject: string; device: string; agent: string }
  | { kind: "local"; device: string; agent: string };

export async function runHandoff(
  config: HandoffConfig, caller: HandoffCaller, name: HandoffOp, args: Record<string, unknown>,
): Promise<OpResult> {
  if (caller.kind === "remote" && !SUBJECT.test(caller.subject)) return err("handoff_auth_required", "An authenticated MCP subject is required.", 403);
  const owner = await digest(JSON.stringify(caller.kind === "local"
    ? ["daemon", config.team, caller.device, caller.agent]
    : caller.device === "remote-mcp"
      ? [config.team, caller.subject, caller.agent]
      : ["remote", config.team, caller.subject, caller.device, caller.agent]));
  try {
    if (name === "get_handoff_status") {
      if (typeof args.id !== "string" || !ID.test(args.id)) return err("invalid_handoff_id", "Invalid handoff ID.", 400);
      const response = await handoffStub(config, args.id).fetch("https://handoff.internal/status", {
        headers: { "x-handoff-owner": owner },
      });
      if (response.status === 404) return err("handoff_unavailable", "The handoff is unavailable.", 404);
      if (response.ok) {
        const result = await response.json<{ state: unknown }>();
        if (result.state === "pending" || result.state === "submitted" || result.state === "expired") {
          return ok({ state: result.state });
        }
      }
    } else {
      const ttl = args.expires_in_seconds;
      if (Object.keys(args).some(key => key !== "expires_in_seconds") ||
          typeof ttl !== "number" || !Number.isInteger(ttl) || ttl < 1 || ttl > MAX_TTL_SECONDS) {
        return err("invalid_handoff_allocation", "Supply only a lifetime from 1 to 604800 seconds. The relay owner reads the submission.", 400);
      }
      const id = randomHex(16);
      const capability = randomHex(32);
      const expiresAt = Date.now() + ttl * 1000;
      const allocation: OwnerAllocation = { owner, reader: "owner", expiresAt, capabilityHash: await digest(capability) };
      const response = await handoffStub(config, id).fetch("https://handoff.internal/allocate", {
        method: "POST",
        body: JSON.stringify(allocation),
      });
      if (response.status === 201) return ok({
        id,
        expires_at: new Date(expiresAt).toISOString(),
        write_url: `${config.origin}/handoff/write/${id}#${capability}`,
        read_url: `${config.origin}/handoff/read/${id}`,
      });
    }
  } catch {
    // Keep provider errors and request data out of MCP output and logs.
  }
  return err("handoff_unavailable", "Handoff storage is unavailable. Retry shortly.", 503);
}

function err(code: string, message: string, status: number): OpResult {
  return { ok: false, error: { code, message, status } };
}

function ok(result: Record<string, unknown>): OpResult {
  return { ok: true, result };
}
