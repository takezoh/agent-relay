/**
 * The rules a call must pass. Pure.
 *
 * There is no visibility or ACL rule: every authenticated device may see every
 * Agent and send to it. What is left is keeping the sender attributed
 * correctly, keeping read state with the recipient, and refusing a recipient
 * that cannot be reached.
 */

import { sameSender, type AgentRef, type Sender } from "../../contract/agent.js";
import { failure, isRetained, type Failure, type MessageRecord } from "./messaging.js";

/** The caller must be one of the Agents its own device declared. */
export function checkCaller(
  declaredAgentIds: readonly string[],
  agentId: string,
): { ok: true } | Failure {
  if (declaredAgentIds.includes(agentId)) return { ok: true };
  return failure(
    "unknown_agent",
    `Agent ${agentId} is not declared by this device; declare it (hello or agents_snapshot) before calling.`,
    403,
  );
}

/**
 * What a delivery over HTTP may carry. It has no connection to greet (`hello`),
 * no keep-alive (`ping`), and nothing that would push device state the socket
 * owns (`agents_snapshot`, `tools_snapshot`); a delivery is a request to act, so
 * `call` is the one frame it means. `tool_result` answers a call that was sent on
 * a socket, and a device answers those on that socket.
 */
export function carriesOverHttp(type: string): boolean {
  return type === "call";
}

export interface RecipientFacts {
  /** The recipient's device exists and is reachable (core/directory.ts). */
  deviceReachable: boolean;
  /** The Agent ids that device declares now. */
  declaredAgentIds: readonly string[];
}

/**
 * Q1 and the declaration rule: an unreachable device is refused with
 * `device_unreachable`, a reachable device that does not declare the Agent with
 * `unknown_agent`. A device that is gone and one that never existed are not
 * told apart.
 *
 * Only Agents receive. A device has no inbox, so a device address is never a
 * recipient.
 */
export function resolveTo(to: AgentRef, facts: RecipientFacts): { ok: true } | Failure {
  if (!facts.deviceReachable) {
    return failure(
      "device_unreachable",
      `Device ${to.device_id} is not reachable: it has not been connected within the grace period, or it never existed.`,
      404,
    );
  }
  if (!facts.declaredAgentIds.includes(to.agent_id)) {
    return failure(
      "unknown_agent",
      `Device ${to.device_id} does not declare agent ${to.agent_id}. Use list_agents for the current addresses.`,
      404,
    );
  }
  return { ok: true };
}

/** A message is the business of its sender and its recipient. */
export function canRead(record: MessageRecord, caller: Sender): boolean {
  return isSender(record, caller) || isRecipient(record, caller);
}

export function isSender(record: MessageRecord, caller: Sender): boolean {
  return sameSender(record.from, caller);
}

export function isRecipient(record: MessageRecord, caller: Sender): boolean {
  return (
    caller.kind === "agent" &&
    record.to.device_id === caller.device_id &&
    record.to.agent_id === caller.agent_id
  );
}

/**
 * Look up a message for a caller. A message that is not retained, or that the
 * caller is neither sender nor recipient of, is `message_not_found`: the tool
 * must not become an existence oracle.
 */
export function visibleMessage(
  record: MessageRecord | null,
  caller: Sender,
  now: string,
  retentionSeconds: number,
): { ok: true; record: MessageRecord } | Failure {
  if (!record || !isRetained(record.created_at, now, retentionSeconds) || !canRead(record, caller)) {
    return failure("message_not_found", "No such message for this caller.", 404);
  }
  return { ok: true, record };
}

/** Only the recipient acknowledges: read state belongs to the recipient. */
export function checkAcknowledge(record: MessageRecord, caller: Sender): { ok: true } | Failure {
  if (isRecipient(record, caller)) return { ok: true };
  return failure(
    "message_not_acknowledgeable",
    "Only the recipient can acknowledge a message; this caller sent it.",
    409,
  );
}

/**
 * `reply_to` must name a message that still exists, and one whose sender can
 * receive. Anyone may reply to any Agent's message: it is a thread reference,
 * not a permission. A message a device sent is not replyable: a device has no
 * inbox, so an answer would go nowhere.
 */
export function checkReplyTo(
  parent: MessageRecord | null,
  now: string,
  retentionSeconds: number,
): { ok: true; parent: MessageRecord } | Failure {
  if (!parent || !isRetained(parent.created_at, now, retentionSeconds)) {
    return failure(
      "unknown_reply_to",
      "reply_to names no message the relay still keeps (messages are deleted after the retention period).",
      404,
    );
  }
  if (parent.from.kind === "device") {
    return failure(
      "message_not_replyable",
      "That message was sent by a device, which cannot receive; start a new message instead.",
      409,
    );
  }
  return { ok: true, parent };
}
