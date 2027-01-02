/**
 * The router's storage port and its row types. Pure: interfaces only, so the
 * app and the tests can depend on the port without the SQL implementation.
 */

import type { AgentDecl } from "../../contract/frames.js";
import type { ToolDefinition } from "../../contract/tools.js";
import type { Sender } from "../../contract/agent.js";
import type { MessageRecord } from "../domain/messaging.js";

export interface DeviceRow {
  device_id: string;
  name?: string;
  platform?: string;
  version?: string;
  connected_at: string;
  last_seen: string;
  agents_observed_at?: string;
  agents_refresh_error?: string;
}

/**
 * Where the router sends a tool call for a device that holds no socket, and
 * the secret it presents there (`authorization: Bearer <secret>`), which the
 * device chose so that it answers only the router.
 */
export interface DeviceTarget {
  url: string;
  secret: string;
}

export interface AgentRow {
  device_id: string;
  agent_id: string;
  name: string;
  description?: string;
  paused?: boolean;
}

/** A device's declared tools, as the router keeps them. */
export interface DeviceToolsRow {
  tools: ToolDefinition[];
  /** When the router stored this list (router clock). */
  updated_at: string;
  /** Entries the checks dropped from the declaration. */
  skipped: number;
}

export interface MessageQuery {
  /** The caller whose box is listed: an Agent (a device has no box to read). */
  caller: Sender;
  box: "inbox" | "sent";
  unreadOnly: boolean;
  /** Only messages the recipient's device has not notified yet. */
  unnotifiedOnly: boolean;
  threadId?: string;
  /** Only messages after this seq (the cursor). */
  afterSeq?: number;
  limit: number;
  /** Retention bound: only `created_at >= cutoff`. */
  cutoff: string;
}

export interface MessagePage {
  records: MessageRecord[];
  /** The seq to continue after, or null on the last page. */
  nextSeq: number | null;
}

export interface StorePort {
  getDevice(deviceId: string): DeviceRow | null;
  listDevices(): DeviceRow[];
  /** Insert or update; absent optional fields keep their stored value. */
  upsertDevice(row: Omit<DeviceRow, "agents_observed_at" | "agents_refresh_error">): void;
  touchDevice(deviceId: string, now: string): void;
  /** Remove a device, its Agents, its tools and its routes. Messages stay (they expire on their own). */
  deleteDevice(deviceId: string): void;

  listAgents(deviceId: string): AgentRow[];
  /** Replace the device's Agent list and clear its refresh error. */
  replaceAgents(deviceId: string, agents: readonly AgentDecl[], observedAt: string): void;
  setAgentsRefreshError(deviceId: string, error: string): void;

  /** The device's last declared tool list, or null if it never declared one. */
  getDeviceTools(deviceId: string): DeviceToolsRow | null;
  /** Replace the device's tool list (hello, tools_snapshot). */
  replaceDeviceTools(deviceId: string, tools: readonly ToolDefinition[], skipped: number, now: string): void;

  /**
   * Where the router delivers a tool call when this device has no socket.
   * Absent means the device is only reachable over its socket.
   */
  setDeviceTarget(deviceId: string, target: DeviceTarget, now: string): void;
  clearDeviceTarget(deviceId: string): void;
  deviceTarget(deviceId: string): DeviceTarget | undefined;

  /**
   * The object in this Worker that is this device (its Durable Object name),
   * which the router wakes with a notify when the device holds no socket.
   * Absent means the device is not an object of this Worker.
   */
  setDeviceObject(deviceId: string, name: string, now: string): void;
  deviceObject(deviceId: string): string | undefined;

  /** Store a message; `duplicate` when its idempotency key is already used. */
  insertMessage(record: MessageRecord): { inserted: true; record: MessageRecord } | { inserted: false };
  getMessage(messageId: string): MessageRecord | null;
  findByIdempotencyKey(from: Sender, key: string): MessageRecord | null;
  /** Free an idempotency key whose message is past retention (`created_at < cutoff`). */
  deleteExpiredByKey(from: Sender, key: string, cutoff: string): void;
  listMessages(query: MessageQuery): MessagePage;
  /** Agents of one device that have messages the device has not notified yet. */
  agentsWithUnnotified(deviceId: string, cutoff: string): string[];
  /**
   * Move the recipient's read position up to this message (never down), which
   * marks it and every earlier message of that inbox read. Returns the message
   * as now stored.
   */
  acknowledge(record: MessageRecord): MessageRecord;
  /** Mark only this message read; the read position does not move. */
  markRead(record: MessageRecord): MessageRecord;
  /**
   * Record that the recipient's device notified this message. Idempotent; no
   * position moves (a device may notify out of order). Returns the message as
   * now stored.
   */
  markNotified(record: MessageRecord): MessageRecord;
  /** Delete up to `limit` messages created before `cutoff`; returns how many. */
  deleteExpired(cutoff: string, limit: number): number;
}
