/**
 * The operations a device calls (`call`) for one of its Agents or for itself. They are
 * the tools of protocol/tools.json: the Remote MCP device and the daemon's
 * Local MCP only relay them.
 *
 * Decisions come from router/core (pure); side effects go through the ports in
 * `OpContext`, so every operation is tested with a fake store and fake device
 * hooks (test/router-ops.spec.ts), without a Durable Object.
 */

import type { Transfers } from "../worker/transfers.js";
import { agentOf, formatAgentRef, isDeviceId, type AgentRef, type Sender } from "../../contract/agent.js";
import {
  presence,
  reachableUntil,
  snapshotStaleness,
  type Presence,
  type RefreshOutcome,
} from "../domain/directory.js";
import {
  createMessage,
  decideIdempotency,
  decodeCursor,
  encodeCursor,
  failure,
  isMessageId,
  publicMessage,
  publicState,
  retentionCutoff,
  validateSendInput,
  type Failure,
} from "../domain/messaging.js";
import { notifyOnStore } from "../domain/notify.js";
import { deviceFailure, findTool, resultTooLarge, validateCallInput } from "../../contract/tools.js";
import { checkAcknowledge, checkCaller, checkReplyTo, isRecipient, resolveTo, visibleMessage } from "../domain/policy.js";
import type { Principal } from "../client.js";
import { isDeviceOp, type CallError, type HandoffOp, type Op } from "../../contract/frames.js";
import type { DeviceRow, StorePort } from "../ports/store.js";

export const DEFAULT_LIST_LIMIT = 20;
export const MAX_LIST_LIMIT = 100;

export interface OpSettings {
  deviceGraceSeconds: number;
  retentionSeconds: number;
  agentsStaleSeconds: number;
}

export interface OpContext {
  store: StorePort;
  transfers?: Transfers;
  /** The caller: an Agent the device declared, or the device itself. Both come from the socket. */
  caller: Sender;
  /** How the calling device authenticated: the owner sign-in or a Service Token. */
  principal: Principal;
  now: string;
  settings: OpSettings;
  /** Is one of the device's sockets open right now? */
  hasSocket(deviceId: string): boolean;
  /** Ask a device that holds a socket for its Agent list and wait a bounded time. */
  refreshAgents(deviceId: string): Promise<RefreshOutcome>;
  /** Fire-and-forget `notify` to a connected device, over its socket or its route. */
  notify(deviceId: string, agentId: string): void;
  newMessageId(): string;
  handoff?(op: HandoffOp, args: Record<string, unknown>): Promise<OpResult>;
  /**
   * Send `tool_call` to a connected device (its socket, else its target) and
   * wait for its `tool_result`, at most `timeoutMs`. The pending call lives in
   * memory only.
   */
  callTool(deviceId: string, request: ToolCallRequest): Promise<ToolCallOutcome>;
}

export interface ToolCallRequest {
  tool: string;
  arguments: Record<string, unknown>;
  /** The calling Agent's address, as the router verified it. */
  caller: string;
  timeoutMs: number;
  requestId?: string;
}

/** What became of one tool_call. */
export type ToolCallOutcome =
  | { kind: "result"; result: Record<string, unknown> }
  /** The device answered ok: false. */
  | { kind: "refused"; error: { code: string; message: string } }
  /** No tool_result within the timeout; the tool may have run. */
  | { kind: "timeout" }
  /** The device's socket closed after the call was sent; the tool may have run. */
  | { kind: "disconnected" }
  /** Too many calls are already waiting on this device. */
  | { kind: "busy" }
  /** Neither a socket nor a target answered the call. */
  | { kind: "offline" };

export type OpResult = { ok: true; result: Record<string, unknown> } | { ok: false; error: CallError };

function fail(problem: Failure): OpResult {
  return { ok: false, error: { code: problem.code, message: problem.message, status: problem.status } };
}

function ok(result: Record<string, unknown>): OpResult {
  return { ok: true, result };
}

export async function runOp(op: Op, args: Record<string, unknown>, ctx: OpContext): Promise<OpResult> {
  if (ctx.caller.kind === "device") {
    // A device speaks for itself to send. It has no inbox, no read state and no
    // tools of its own to call, so the Agent operations stay out of reach.
    if (!isDeviceOp(op)) {
      return fail(
        failure(
          "agent_only",
          `${op} is an Agent operation; this call came from the device itself, which only sends.`,
          403,
        ),
      );
    }
  } else {
    const declared = ctx.store.listAgents(ctx.caller.device_id).map((agent) => agent.agent_id);
    const caller = checkCaller(declared, ctx.caller.agent_id);
    if (!caller.ok) return fail(caller);
  }

  switch (op) {
    case "allocate_handoff":
    case "get_handoff_status":
      return ctx.handoff ? await ctx.handoff(op, args) :
        fail(failure("handoff_unavailable", "Handoff is unavailable for this caller.", 403));
    case "begin_transfer":
    case "transfer_status":
    case "list_attachments":
    case "complete_transfer":
    case "abort_transfer":
      return ctx.transfers ? ok(await ctx.transfers.operation(op,args,ctx.caller)) : fail(failure("transfer_unavailable","Transfer storage unavailable.",503));
    case "list_agents":
      return await listAgents(ctx);
    case "list_devices":
      return listDevices(ctx);
    case "send_message":
      return await sendMessage(args, ctx);
    case "list_messages":
      return listMessages(args, ctx);
    case "get_message":
      return getMessage(args, ctx);
    case "acknowledge":
      return acknowledge(args, ctx);
    case "mark_notified":
      return markNotified(args, ctx);
    case "mark_read":
      return markRead(args, ctx);
    case "get_device_tools":
      return getDeviceTools(args, ctx);
    case "call_device_tool":
      return await callDeviceTool(args, ctx);
  }
}

// ------------------------------------------------------------------ agents

function presenceOf(device: DeviceRow, ctx: OpContext): Presence {
  return presence({
    socket: ctx.hasSocket(device.device_id),
    routed:
      ctx.store.deviceTarget(device.device_id) !== undefined || ctx.store.deviceObject(device.device_id) !== undefined,
    lastSeen: device.last_seen,
    now: ctx.now,
    graceSeconds: ctx.settings.deviceGraceSeconds,
  });
}

function reachable(device: DeviceRow, ctx: OpContext): boolean {
  return presenceOf(device, ctx) !== "gone";
}

function deviceInfo(device: DeviceRow, ctx: OpContext): Record<string, unknown> {
  const connected = presenceOf(device, ctx) === "connected";
  const staleness = snapshotStaleness({
    observedAt: device.agents_observed_at ?? null,
    connected,
    now: ctx.now,
    staleSeconds: ctx.settings.agentsStaleSeconds,
    lastRefreshError: device.agents_refresh_error ?? null,
  });
  return {
    device_id: device.device_id,
    name: device.name ?? null,
    platform: device.platform ?? null,
    version: device.version ?? null,
    connected,
    last_seen: device.last_seen,
    reachable_until: reachableUntil({
      socket: ctx.hasSocket(device.device_id),
      lastSeen: device.last_seen,
      graceSeconds: ctx.settings.deviceGraceSeconds,
    }),
    stale: staleness.stale,
    stale_reasons: staleness.reasons,
  };
}

/** Devices only: an Agent list is `list_agents`, and tools are `get_device_tools`. */
function listDevices(ctx: OpContext): OpResult {
  const devices = ctx.store.listDevices().filter((device) => reachable(device, ctx));
  return ok({ devices: devices.map((device) => deviceInfo(device, ctx)) });
}

async function listAgents(ctx: OpContext): Promise<OpResult> {
  const devices = ctx.store.listDevices().filter((device) => reachable(device, ctx));
  // A device on a socket is re-read first, so an Agent that was removed is not
  // listed. A failed or slow re-read leaves the stored list as it was. A routed
  // device keeps its list current itself on every check-in.
  await Promise.all(
    devices.filter((device) => ctx.hasSocket(device.device_id)).map((device) => ctx.refreshAgents(device.device_id)),
  );
  const agents: Record<string, unknown>[] = [];
  for (const device of devices) {
    for (const agent of ctx.store.listAgents(device.device_id)) {
      agents.push({
        agent: formatAgentRef(agent),
        agent_id: agent.agent_id,
        device_id: agent.device_id,
        name: agent.name,
        description: agent.description ?? null,
        paused: agent.paused ?? false,
        self: agent.device_id === ctx.caller.device_id && agentOf(ctx.caller)?.agent_id === agent.agent_id,
      });
    }
  }
  return ok({ agents });
}

// ---------------------------------------------------------------- messages

async function sendMessage(args: Record<string, unknown>, ctx: OpContext): Promise<OpResult> {
  const validation = validateSendInput(args);
  if (!validation.ok) return fail(validation);
  const input = validation.value;
  const cutoff = retentionCutoff(ctx.now, ctx.settings.retentionSeconds);

  // The key is checked before reachability: a retry of a message that was
  // accepted gets the same answer even if its recipient has gone since. A key
  // whose message is past retention is free again (design v6 §1.10, hole 3).
  const rawIds = args.attachments === undefined ? [] : args.attachments;
  if (!Array.isArray(rawIds) || rawIds.length > 10 || rawIds.some(id => typeof id !== "string") || new Set(rawIds).size !== rawIds.length) {
    return fail(failure("invalid_attachments", "attachments must contain up to ten distinct transfer IDs.", 400));
  }
  const requestedIds: string[] = rawIds;
  function replay() {
    if (!input.idempotency_key) return;
    ctx.store.deleteExpiredByKey(ctx.caller, input.idempotency_key, cutoff);
    const existing = ctx.store.findByIdempotencyKey(ctx.caller, input.idempotency_key);
    if (!existing) return;
    const attachments = ctx.transfers?.refs(existing.id) ?? [];
    if (decideIdempotency(existing,input) === "replay" && attachments.length === requestedIds.length &&
        attachments.every(ref => requestedIds.includes(ref.transfer_id))) {
      return ok({message:{...publicMessage(existing),attachments},idempotent_replay:true});
    }
    return fail(failure("idempotency_conflict","This idempotency_key was already used with different content.",409));
  }
  const previous = replay();
  if (previous) return previous;

  const device = ctx.store.getDevice(input.to.device_id);
  const recipient = device === null ? "gone" : presenceOf(device, ctx);
  const deviceReachable = recipient !== "gone";
  // The recipient's current Agents: a device on a socket is asked first, so an
  // Agent it no longer has is refused here instead of being stored.
  if (deviceReachable && ctx.hasSocket(input.to.device_id)) {
    await ctx.refreshAgents(input.to.device_id);
  }
  const declared = deviceReachable ? ctx.store.listAgents(input.to.device_id).map((agent) => agent.agent_id) : [];
  const target = resolveTo(input.to, { deviceReachable, declaredAgentIds: declared });
  if (!target.ok) return fail(target);

  let parentThreadId: string | undefined;
  if (input.reply_to) {
    const parent = checkReplyTo(ctx.store.getMessage(input.reply_to), ctx.now, ctx.settings.retentionSeconds);
    if (!parent.ok) return fail(parent);
    parentThreadId = parent.parent.thread_id;
  }

  const record = createMessage({
    id: ctx.newMessageId(),
    from: ctx.caller,
    send: input,
    ...(parentThreadId ? { parentThreadId } : {}),
    now: ctx.now,
  });
  const concurrentReplay = replay();
  if (concurrentReplay) return concurrentReplay;
  const insert = () => {
    ctx.transfers?.validateAttachments(requestedIds, ctx.caller);
    const stored = ctx.store.insertMessage(record);
    if (stored.inserted) ctx.transfers?.attach(requestedIds,record.id,formatAgentRef(input.to),Date.parse(ctx.now)+ctx.settings.retentionSeconds*1000);
    return stored;
  };
  const stored = requestedIds.length && ctx.transfers ? ctx.transfers.transaction(insert) : insert();
  if (!stored.inserted) return replay() ?? fail(failure("idempotency_conflict","Message already exists.",409));

  if (notifyOnStore({ recipientConnected: recipient === "connected", recipientDeclared: true })) {
    ctx.notify(input.to.device_id, input.to.agent_id);
  }
  return ok({ message: {...publicMessage(stored.record), attachments:ctx.transfers?.refs(stored.record.id) ?? []}, idempotent_replay: false });
}

function clampLimit(raw: unknown): number {
  if (typeof raw !== "number" || !Number.isFinite(raw) || raw <= 0) return DEFAULT_LIST_LIMIT;
  return Math.min(Math.floor(raw), MAX_LIST_LIMIT);
}

function listMessages(args: Record<string, unknown>, ctx: OpContext): OpResult {
  const box = args.box ?? "inbox";
  if (box !== "inbox" && box !== "sent") {
    return fail(failure("invalid_box", 'box must be "inbox" or "sent".', 400));
  }
  const unreadOnly = args.unread_only === true;
  if (unreadOnly && box === "sent") {
    return fail(failure("invalid_unread_only", "unread_only applies to the inbox.", 400));
  }
  // A device reads what it has not notified yet; an Agent reads what it has not
  // read. Both are inbox-only, like unread_only.
  const unnotifiedOnly = args.unnotified_only === true;
  if (unnotifiedOnly && box === "sent") {
    return fail(failure("invalid_unnotified_only", "unnotified_only applies to the inbox.", 400));
  }
  let threadId: string | undefined;
  if (args.conversation !== undefined) {
    if (!isMessageId(args.conversation)) {
      return fail(failure("invalid_message_id", "conversation must be a message id (msg_...).", 400));
    }
    const found = visibleMessage(
      ctx.store.getMessage(args.conversation),
      ctx.caller,
      ctx.now,
      ctx.settings.retentionSeconds,
    );
    if (!found.ok) return fail(found);
    threadId = found.record.thread_id;
  }
  let afterSeq: number | undefined;
  if (args.cursor !== undefined && args.cursor !== null) {
    const decoded = decodeCursor(args.cursor);
    if (!decoded.ok) return fail(decoded);
    afterSeq = decoded.seq;
  }
  const page = ctx.store.listMessages({
    caller: ctx.caller,
    box,
    unreadOnly,
    unnotifiedOnly,
    ...(threadId ? { threadId } : {}),
    ...(afterSeq !== undefined ? { afterSeq } : {}),
    limit: clampLimit(args.limit),
    cutoff: retentionCutoff(ctx.now, ctx.settings.retentionSeconds),
  });
  return ok({
    messages: page.records.map(record=>({...publicMessage(record), attachments:ctx.transfers?.refs(record.id) ?? []})),
    next_cursor: page.nextSeq === null ? null : encodeCursor(page.nextSeq),
  });
}

function loadVisible(args: Record<string, unknown>, ctx: OpContext) {
  if (!isMessageId(args.message_id)) {
    return failure("invalid_message_id", "message_id must look like msg_...", 400);
  }
  return visibleMessage(ctx.store.getMessage(args.message_id), ctx.caller, ctx.now, ctx.settings.retentionSeconds);
}

function getMessage(args: Record<string, unknown>, ctx: OpContext): OpResult {
  const found = loadVisible(args, ctx);
  if (!found.ok) return fail(found);
  return ok({ message: {...publicMessage(found.record), attachments:ctx.transfers?.refs(found.record.id) ?? []} });
}

/**
 * The recipient's device says it notified this message. It moves nothing else:
 * whether the Agent read it is the Agent's own acknowledge.
 */
function markNotified(args: Record<string, unknown>, ctx: OpContext): OpResult {
  const found = loadVisible(args, ctx);
  if (!found.ok) return fail(found);
  if (!isRecipient(found.record, ctx.caller)) {
    return fail(failure("message_not_notifiable", "Only the recipient's device notifies a message.", 409));
  }
  const record = ctx.store.markNotified(found.record);
  return ok({ message_id: record.id, state: publicState(record) });
}

function acknowledge(args: Record<string, unknown>, ctx: OpContext): OpResult {
  const found = loadVisible(args, ctx);
  if (!found.ok) return fail(found);
  const allowed = checkAcknowledge(found.record, ctx.caller);
  if (!allowed.ok) return fail(allowed);
  // The recipient's read position moves up to this message: it and every
  // earlier message of the inbox are read. It never moves back.
  const record = ctx.store.acknowledge(found.record);
  const agent = agentOf(ctx.caller);
  if (record.seq !== undefined && agent) ctx.transfers?.read(formatAgentRef(agent), record.seq);
  return ok({ message_id: record.id, state: record.read ? "read" : "delivered" });
}

function markRead(args: Record<string, unknown>, ctx: OpContext): OpResult {
  const found = loadVisible(args, ctx);
  if (!found.ok) return fail(found);
  const allowed = checkAcknowledge(found.record, ctx.caller);
  if (!allowed.ok) return fail(allowed);
  // Only this message is read. The cumulative read position is untouched, so
  // earlier messages stay unread.
  const record = ctx.store.markRead(found.record);
  return ok({ message_id: record.id, state: record.read ? "read" : "delivered" });
}

// ------------------------------------------------------------ device tools

function unreachableDevice(deviceId: string): OpResult {
  // A device that is gone and one that never existed are not told apart.
  return fail(failure("device_unreachable", `Device ${deviceId} is not reachable.`, 404));
}

function getDeviceTools(args: Record<string, unknown>, ctx: OpContext): OpResult {
  if (!isDeviceId(args.device)) {
    return fail(failure("invalid_device", "device must be a device_id, as list_devices returns it.", 400));
  }
  const device = ctx.store.getDevice(args.device);
  if (!device || !reachable(device, ctx)) return unreachableDevice(args.device);
  const declared = ctx.store.getDeviceTools(args.device);
  return ok({
    device: deviceInfo(device, ctx),
    tools: declared?.tools ?? [],
    updated_at: declared?.updated_at ?? null,
    skipped_tools: declared?.skipped ?? 0,
  });
}

async function callDeviceTool(args: Record<string, unknown>, ctx: OpContext): Promise<OpResult> {
  const validation = validateCallInput(args);
  if (!validation.ok) return fail(validation);
  const input = validation.value;

  const device = ctx.store.getDevice(input.device);
  const state = device === null ? "gone" : presenceOf(device, ctx);
  if (state === "gone") return unreachableDevice(input.device);
  // A call needs the device now: nothing is queued for later.
  if (state === "away") return deviceOffline(input.device);
  const tool = findTool(ctx.store.getDeviceTools(input.device)?.tools ?? [], input.tool);
  if (!tool) {
    return fail(failure("unknown_tool", `Device ${input.device} declares no tool named ${input.tool}.`, 404));
  }
  if (tool["requiresHuman"] === true && ctx.principal !== "human") {
    return fail(
      failure(
        "forbidden",
        `Tool ${input.tool} runs only for a human caller; this call came through a device credential.`,
        403,
      ),
    );
  }

  // Only an Agent calls tools; runOp never lets a device caller reach this.
  const agent = agentOf(ctx.caller);
  if (!agent) {
    return fail(failure("agent_only", "call_device_tool is an Agent operation.", 403));
  }
  const outcome = await ctx.callTool(input.device, {
    tool: input.tool,
    arguments: input.arguments,
    caller: formatAgentRef(agent),
    timeoutMs: input.timeoutSeconds * 1000,
    ...(input.requestId !== undefined ? { requestId: input.requestId } : {}),
  });
  switch (outcome.kind) {
    case "result":
      if (resultTooLarge(outcome.result)) {
        return fail(failure("result_too_large", "The device's result is larger than 256 KiB.", 502));
      }
      return ok({ device_id: input.device, tool: input.tool, result: outcome.result });
    case "refused":
      return { ok: false, error: deviceFailure(outcome.error) };
    case "timeout":
      return fail(
        failure(
          "tool_timeout",
          `No result within ${input.timeoutSeconds}s. The tool may have run; retry with the same request_id.`,
          504,
        ),
      );
    case "disconnected":
      return fail(
        failure(
          "tool_outcome_unknown",
          "The device disconnected before it answered. The tool may have run; retry with the same request_id.",
          502,
        ),
      );
    case "busy":
      return fail(failure("device_busy", `Device ${input.device} has too many calls waiting; retry later.`, 503));
    case "offline":
      return deviceOffline(input.device);
  }
}

function deviceOffline(deviceId: string): OpResult {
  return fail(failure("device_offline", `Device ${deviceId} is not connected right now; retry later.`, 503));
}
