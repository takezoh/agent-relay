/**
 * An in-memory StorePort for tests of the router operations: the same contract
 * as the SQLite store (router/store.ts), without a Durable Object, including its
 * read model: one read position (highest acknowledged seq) per recipient Agent.
 */

import type { AgentRef } from "../src/contract/agent.js";
import type { MessageRecord } from "../src/router/domain/messaging.js";
import type { ToolDefinition } from "../src/contract/tools.js";
import type { AgentRow, DeviceRow, DeviceToolsRow, MessagePage, MessageQuery, StorePort } from "../src/router/ports/store.js";
import type { AgentDecl } from "../src/contract/frames.js";

export class MemoryStore implements StorePort {
  readonly devices = new Map<string, DeviceRow>();
  readonly agents = new Map<string, AgentRow[]>();
  readonly tools = new Map<string, DeviceToolsRow>();
  readonly messages: MessageRecord[] = [];
  /** `<device>/<agent>` -> highest acknowledged seq. */
  readonly positions = new Map<string, number>();
  /** Individual receipts, as relay_message_reads. */
  readonly receipts = new Set<number>();
  private seq = 0;

  private isRead(message: MessageRecord): boolean {
    const seq = message.seq ?? 0;
    return seq <= (this.positions.get(`${message.to_device}/${message.to_agent}`) ?? 0) || this.receipts.has(seq);
  }

  private view(message: MessageRecord): MessageRecord {
    return { ...message, read: this.isRead(message) };
  }

  getDevice(deviceId: string): DeviceRow | null {
    return this.devices.get(deviceId) ?? null;
  }

  listDevices(): DeviceRow[] {
    return [...this.devices.values()].sort((a, b) => a.device_id.localeCompare(b.device_id));
  }

  upsertDevice(row: Omit<DeviceRow, "agents_observed_at" | "agents_refresh_error">): void {
    const existing = this.devices.get(row.device_id);
    this.devices.set(row.device_id, {
      ...existing,
      ...Object.fromEntries(Object.entries(row).filter(([, value]) => value !== undefined)),
    } as DeviceRow);
  }

  touchDevice(deviceId: string, now: string): void {
    const device = this.devices.get(deviceId);
    if (device) device.last_seen = now;
  }

  deleteDevice(deviceId: string): void {
    this.devices.delete(deviceId);
    this.agents.delete(deviceId);
    this.tools.delete(deviceId);
  }

  listAgents(deviceId: string): AgentRow[] {
    return [...(this.agents.get(deviceId) ?? [])];
  }

  replaceAgents(deviceId: string, agents: readonly AgentDecl[], observedAt: string): void {
    this.agents.set(
      deviceId,
      agents.map((agent) => ({ device_id: deviceId, ...agent })),
    );
    const device = this.devices.get(deviceId);
    if (device) {
      device.agents_observed_at = observedAt;
      delete device.agents_refresh_error;
    }
  }

  getDeviceTools(deviceId: string): DeviceToolsRow | null {
    const row = this.tools.get(deviceId);
    return row ? { ...row, tools: [...row.tools] } : null;
  }

  replaceDeviceTools(deviceId: string, tools: readonly ToolDefinition[], skipped: number, now: string): void {
    this.tools.set(deviceId, { tools: [...tools], updated_at: now, skipped });
  }

  setAgentsRefreshError(deviceId: string, error: string): void {
    const device = this.devices.get(deviceId);
    if (device) device.agents_refresh_error = error;
  }

  insertMessage(record: MessageRecord): { inserted: true; record: MessageRecord } | { inserted: false } {
    const clash = this.messages.some(
      (message) =>
        message.id === record.id ||
        (record.idempotency_key !== undefined &&
          message.idempotency_key === record.idempotency_key &&
          message.from_device === record.from_device &&
          message.from_agent === record.from_agent),
    );
    if (clash) return { inserted: false };
    const stored = { ...record, seq: (this.seq += 1), read: false };
    this.messages.push(stored);
    return { inserted: true, record: this.view(stored) };
  }

  getMessage(messageId: string): MessageRecord | null {
    const found = this.messages.find((message) => message.id === messageId);
    return found ? this.view(found) : null;
  }

  findByIdempotencyKey(from: AgentRef, key: string): MessageRecord | null {
    const found = this.messages.find(
      (message) =>
        message.from_device === from.device_id &&
        message.from_agent === from.agent_id &&
        message.idempotency_key === key,
    );
    return found ? this.view(found) : null;
  }

  deleteExpiredByKey(from: AgentRef, key: string, cutoff: string): void {
    this.remove(
      (message) =>
        message.from_device === from.device_id &&
        message.from_agent === from.agent_id &&
        message.idempotency_key === key &&
        message.created_at < cutoff,
    );
  }

  listMessages(query: MessageQuery): MessagePage {
    const matches = this.messages.filter((message) => {
      const own =
        query.box === "inbox"
          ? message.to_device === query.agent.device_id && message.to_agent === query.agent.agent_id
          : message.from_device === query.agent.device_id && message.from_agent === query.agent.agent_id;
      return (
        own &&
        message.created_at >= query.cutoff &&
        (!query.unreadOnly || !this.isRead(message)) &&
        (query.threadId === undefined || message.thread_id === query.threadId) &&
        (query.afterSeq === undefined || (message.seq ?? 0) > query.afterSeq)
      );
    });
    const records = matches.slice(0, query.limit).map((message) => this.view(message));
    const last = records[records.length - 1];
    return { records, nextSeq: matches.length > query.limit && last?.seq !== undefined ? last.seq : null };
  }

  agentsWithUnread(deviceId: string, cutoff: string): string[] {
    return [
      ...new Set(
        this.messages
          .filter((message) => message.to_device === deviceId && message.created_at >= cutoff && !this.isRead(message))
          .map((message) => message.to_agent),
      ),
    ];
  }

  acknowledge(record: MessageRecord): MessageRecord {
    const key = `${record.to_device}/${record.to_agent}`;
    this.positions.set(key, Math.max(this.positions.get(key) ?? 0, record.seq ?? 0));
    return this.getMessage(record.id) ?? { ...record, read: true };
  }

  markRead(record: MessageRecord): MessageRecord {
    if (record.seq !== undefined) this.receipts.add(record.seq);
    return this.getMessage(record.id) ?? { ...record, read: true };
  }

  deleteExpired(cutoff: string, limit: number): number {
    const victims = this.messages.filter((message) => message.created_at < cutoff).slice(0, limit);
    this.remove((message) => victims.includes(message));
    return victims.length;
  }

  private remove(match: (message: MessageRecord) => boolean): void {
    for (let i = this.messages.length - 1; i >= 0; i -= 1) {
      if (match(this.messages[i]!)) this.messages.splice(i, 1);
    }
  }
}
